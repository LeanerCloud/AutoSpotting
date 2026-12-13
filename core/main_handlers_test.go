// Copyright (c) 2016-2022 Cristian Măgherușan-Stanciu
// Licensed under the Open Software License version 3.0

package autospotting

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/ioutil"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/autoscaling"
	"github.com/aws/aws-sdk-go/service/cloudformation"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/sqs"
	ec2instancesinfo "github.com/cristim/ec2-instances-info"
)

// mainTestInstanceData returns the static instance catalog, loaded once.
var cachedInstanceData *ec2instancesinfo.InstanceData

func mainTestInstanceData() *ec2instancesinfo.InstanceData {
	if cachedInstanceData == nil {
		data, err := ec2instancesinfo.Data()
		if err != nil {
			panic(err)
		}
		cachedInstanceData = data
	}
	return cachedInstanceData
}

// newMainTestAutoSpotting builds an AutoSpotting with a test config and
// installs it as the package-global instance, restoring both afterwards.
func newMainTestAutoSpotting(t *testing.T, cfg *Config) *AutoSpotting {
	t.Helper()
	if cfg == nil {
		cfg = &Config{}
	}
	if cfg.MainRegion == "" {
		cfg.MainRegion = "us-east-1"
	}
	if cfg.InstanceData == nil {
		cfg.InstanceData = mainTestInstanceData()
	}
	if cfg.LogFile == nil {
		cfg.LogFile = ioutil.Discard
	}
	if cfg.FinalRecap == nil {
		cfg.FinalRecap = make(map[string][]string)
	}
	a := &AutoSpotting{config: cfg}
	origAs := as
	origSavings := totalSavings
	as = a
	totalSavings = 0
	t.Cleanup(func() {
		as = origAs
		totalSavings = origSavings
	})
	return a
}

func mainTestSetEnv(t *testing.T, key, value string, unset bool) {
	t.Helper()
	orig, existed := os.LookupEnv(key)
	if unset {
		_ = os.Unsetenv(key)
	} else {
		_ = os.Setenv(key, value)
	}
	t.Cleanup(func() {
		if existed {
			_ = os.Setenv(key, orig)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

func stubConnectServices(t *testing.T, ec2Conn mockEC2, asgConn mockASG, sqsConn mockSQS) {
	t.Helper()
	orig := connectServices
	connectServices = func(c *connections, region, mainRegion string) {
		c.ec2 = ec2Conn
		c.autoScaling = asgConn
		c.sqs = sqsConn
		c.cloudFormation = mockCloudFormation{
			dso: &cloudformation.DescribeStacksOutput{
				Stacks: []*cloudformation.Stack{{StackStatus: aws.String("CREATE_COMPLETE")}},
			},
		}
		c.region = region
	}
	t.Cleanup(func() { connectServices = orig })
}

func stubMetering(t *testing.T, err error) {
	t.Helper()
	orig := meterMarketplaceUsage
	meterMarketplaceUsage = func(savings float64) error { return err }
	t.Cleanup(func() { meterMarketplaceUsage = orig })
}

func stubSpotTermination(t *testing.T, st SpotTermination) {
	t.Helper()
	orig := newSpotTerminationFunc
	newSpotTerminationFunc = func(region string) SpotTermination { return st }
	t.Cleanup(func() { newSpotTerminationFunc = orig })
}

func mainTestInstance(id string, tags map[string]string) *ec2.Instance {
	var ec2Tags []*ec2.Tag
	for k, v := range tags {
		ec2Tags = append(ec2Tags, &ec2.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return &ec2.Instance{
		InstanceId:         aws.String(id),
		InstanceType:       aws.String("t2.micro"),
		State:              &ec2.InstanceState{Name: aws.String("running")},
		Placement:          &ec2.Placement{AvailabilityZone: aws.String("us-east-1a")},
		VirtualizationType: aws.String("hvm"),
		ImageId:            aws.String("ami-123"),
		Tags:               ec2Tags,
	}
}

func mainTestASG(name string, instanceIDs ...string) *autoscaling.Group {
	var insts []*autoscaling.Instance
	for _, id := range instanceIDs {
		insts = append(insts, &autoscaling.Instance{
			InstanceId:           aws.String(id),
			ProtectedFromScaleIn: aws.Bool(false),
			LifecycleState:       aws.String("InService"),
			AvailabilityZone:     aws.String("us-east-1a"),
		})
	}
	return &autoscaling.Group{
		AutoScalingGroupName:    aws.String(name),
		LaunchConfigurationName: aws.String("lc1"),
		DesiredCapacity:         aws.Int64(2),
		MaxSize:                 aws.Int64(5),
		MinSize:                 aws.Int64(0),
		Instances:               insts,
		Tags: []*autoscaling.TagDescription{
			{Key: aws.String("spot-enabled"), Value: aws.String("true")},
		},
	}
}

func mainTestEC2Mock(insts ...*ec2.Instance) mockEC2 {
	return mockEC2{
		dio: &ec2.DescribeInstancesOutput{
			Reservations: []*ec2.Reservation{{Instances: insts}},
		},
		diao: &ec2.DescribeInstanceAttributeOutput{
			DisableApiTermination: &ec2.AttributeBooleanValue{Value: aws.Bool(false)},
		},
		dsphpo: []*ec2.DescribeSpotPriceHistoryOutput{{}},
		damio:  &ec2.DescribeImagesOutput{},
		clto:   &ec2.CreateLaunchTemplateOutput{},
	}
}

func mainTestASGMock(groups ...*autoscaling.Group) mockASG {
	return mockASG{
		dasgo: &autoscaling.DescribeAutoScalingGroupsOutput{AutoScalingGroups: groups},
		dlco: &autoscaling.DescribeLaunchConfigurationsOutput{
			LaunchConfigurations: []*autoscaling.LaunchConfiguration{
				{LaunchConfigurationName: aws.String("lc1"), ImageId: aws.String("ami-123")},
			},
		},
		dasio: &autoscaling.DescribeAutoScalingInstancesOutput{
			AutoScalingInstances: []*autoscaling.InstanceDetails{
				{LifecycleState: aws.String("InService")},
			},
		},
		dlho:    &autoscaling.DescribeLifecycleHooksOutput{},
		spo:     &autoscaling.SuspendProcessesOutput{},
		rpo:     &autoscaling.ResumeProcessesOutput{},
		tiiasgo: &autoscaling.TerminateInstanceInAutoScalingGroupOutput{Activity: &autoscaling.Activity{Description: aws.String("terminated")}},
		aio:     &autoscaling.AttachInstancesOutput{},
		uasgo:   &autoscaling.UpdateAutoScalingGroupOutput{},
		dio:     &autoscaling.DetachInstancesOutput{},
	}
}

func rawCloudWatchEvent(detailType, detail string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(
		`{"detail-type":%s,"region":"us-east-1","detail":%s}`, strconv.Quote(detailType), detail))
}

func TestRunningFromLambda(t *testing.T) {
	mainTestSetEnv(t, "AWS_LAMBDA_FUNCTION_NAME", "", true)
	if RunningFromLambda() {
		t.Errorf("RunningFromLambda() = true without AWS_LAMBDA_FUNCTION_NAME, want false")
	}

	mainTestSetEnv(t, "AWS_LAMBDA_FUNCTION_NAME", "my-function", false)
	if !RunningFromLambda() {
		t.Errorf("RunningFromLambda() = false with AWS_LAMBDA_FUNCTION_NAME set, want true")
	}
}

func TestSetupLoggingDebugEnv(t *testing.T) {
	origDebug := debug
	// setupLogging also changes the standard logger's output and flags, so
	// save and restore both alongside debug.
	origLogWriter := log.Writer()
	origLogFlags := log.Flags()
	t.Cleanup(func() {
		debug = origDebug
		log.SetOutput(origLogWriter)
		log.SetFlags(origLogFlags)
	})

	var buf bytes.Buffer
	cfg := &Config{LogFile: &buf, LogFlag: 0}

	mainTestSetEnv(t, "AUTOSPOTTING_DEBUG", "true", false)
	cfg.setupLogging()
	debug.Println("hello-debug")
	if !strings.Contains(buf.String(), "hello-debug") {
		t.Errorf("debug output not written to log file when AUTOSPOTTING_DEBUG=true, got %q", buf.String())
	}

	buf.Reset()
	mainTestSetEnv(t, "AUTOSPOTTING_DEBUG", "false", false)
	cfg.setupLogging()
	debug.Println("hello-discarded")
	if buf.Len() != 0 {
		t.Errorf("debug output written to log file when AUTOSPOTTING_DEBUG=false, got %q", buf.String())
	}
}

func Test_getRegionsSkipsNilEntries(t *testing.T) {
	a := newMainTestAutoSpotting(t, nil)
	a.mainEC2Conn = mockEC2{dro: &ec2.DescribeRegionsOutput{
		Regions: []*ec2.Region{nil, {}, {RegionName: aws.String("us-east-1")}},
	}}

	got, err := a.getRegions()
	if err != nil {
		t.Fatalf("getRegions() error = %v, want nil", err)
	}
	if len(got) != 1 || got[0] != "us-east-1" {
		t.Errorf("getRegions() = %v, want [us-east-1]", got)
	}
}

func TestConvertRawEventToCloudwatchEvent(t *testing.T) {
	inner := `{"detail-type":"Scheduled Event","region":"us-east-1","detail":{}}`

	tests := []struct {
		name       string
		raw        string
		wantErr    bool
		wantType   string
		wantHandle string
	}{
		{name: "invalid json", raw: "{invalid", wantErr: true},
		{name: "direct cloudwatch event", raw: inner, wantType: "Scheduled Event"},
		{
			name:       "sqs wrapped cloudwatch event",
			raw:        fmt.Sprintf(`{"Records":[{"body":%s,"receiptHandle":"rh-123"}]}`, strconv.Quote(inner)),
			wantType:   "Scheduled Event",
			wantHandle: "rh-123",
		},
		{name: "sqs wrapped invalid body", raw: fmt.Sprintf(`{"Records":[{"body":%s,"receiptHandle":"rh-123"}]}`, strconv.Quote("{invalid")), wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newMainTestAutoSpotting(t, nil)
			raw := json.RawMessage(tt.raw)
			got, err := a.convertRawEventToCloudwatchEvent(&raw)
			if (err != nil) != tt.wantErr {
				t.Fatalf("convertRawEventToCloudwatchEvent() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				if got != nil {
					t.Errorf("convertRawEventToCloudwatchEvent() = %v, want nil on error", got)
				}
				return
			}
			if got.DetailType != tt.wantType {
				t.Errorf("DetailType = %q, want %q", got.DetailType, tt.wantType)
			}
			if a.config.sqsReceiptHandle != tt.wantHandle {
				t.Errorf("sqsReceiptHandle = %q, want %q", a.config.sqsReceiptHandle, tt.wantHandle)
			}
		})
	}
}

func validLifecycleEvent() CloudTrailEvent {
	return CloudTrailEvent{
		EventName:    "CompleteLifecycleAction",
		AwsRegion:    "us-east-1",
		ErrorCode:    "ValidationException",
		ErrorMessage: "No active Lifecycle Action found with instance ID i-123",
		RequestParameters: RequestParameters{
			InstanceID:            "i-123",
			LifecycleActionResult: "CONTINUE",
			AutoScalingGroupName:  "asg1",
		},
	}
}

func TestIsValidLifecycleHookEvent(t *testing.T) {
	if !isValidLifecycleHookEvent(validLifecycleEvent()) {
		t.Errorf("isValidLifecycleHookEvent(valid) = false, want true")
	}

	mutations := map[string]func(*CloudTrailEvent){
		"wrong event name":    func(e *CloudTrailEvent) { e.EventName = "Other" },
		"wrong error code":    func(e *CloudTrailEvent) { e.ErrorCode = "Other" },
		"wrong action result": func(e *CloudTrailEvent) { e.RequestParameters.LifecycleActionResult = "ABANDON" },
		"wrong error message": func(e *CloudTrailEvent) { e.ErrorMessage = "something else" },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			e := validLifecycleEvent()
			mutate(&e)
			if isValidLifecycleHookEvent(e) {
				t.Errorf("isValidLifecycleHookEvent(%s) = true, want false", name)
			}
		})
	}
}

func TestEventHandlerDispatch(t *testing.T) {
	t.Run("nil event runs cron path which returns on region scan error", func(t *testing.T) {
		a := newMainTestAutoSpotting(t, nil)
		a.mainEC2Conn = mockEC2{drerr: errors.New("no regions")}
		a.EventHandler(nil)
	})

	t.Run("invalid event is rejected by processEvent", func(t *testing.T) {
		a := newMainTestAutoSpotting(t, nil)
		raw := json.RawMessage("{invalid")
		a.EventHandler(&raw)
	})
}

func TestProcessCronEventRegionsError(t *testing.T) {
	a := newMainTestAutoSpotting(t, nil)
	a.mainEC2Conn = mockEC2{drerr: errors.New("boom")}

	a.ProcessCronEvent()

	if a.config.FilterByTags != "spot-enabled=true" {
		t.Errorf("FilterByTags = %q, want spot-enabled=true", a.config.FilterByTags)
	}
	if a.config.TagFilteringMode != "opt-in" {
		t.Errorf("TagFilteringMode = %q, want opt-in", a.config.TagFilteringMode)
	}
	if a.config.FinalRecap == nil {
		t.Errorf("FinalRecap is nil, want initialized map")
	}
}

func TestProcessEventDispatch(t *testing.T) {
	tests := []struct {
		name    string
		cfg     *Config
		raw     json.RawMessage
		wantErr bool
	}{
		{name: "invalid json", raw: json.RawMessage("{invalid"), wantErr: true},
		{name: "unknown detail type", raw: rawCloudWatchEvent("Something Else", `{}`), wantErr: true},
		{
			name: "scheduled event",
			raw:  rawCloudWatchEvent(ScheduledEventMessage, `{}`),
		},
		{
			name: "cloudtrail event with unexpected detail",
			raw:  rawCloudWatchEvent(AWSAPICallCloudTrailMessage, `{"eventName":"Other"}`),
		},
		{
			name: "instance state change in disabled region",
			cfg:  &Config{Regions: "eu-west-1"},
			raw:  rawCloudWatchEvent(InstanceStateChangeNotificationMessage, `{"instance-id":"i-123","state":"running"}`),
		},
		{
			name: "spot interruption without instance id",
			raw:  rawCloudWatchEvent(SpotInstanceInterruptionWarningMessage, `{"instance-action":"terminate"}`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newMainTestAutoSpotting(t, tt.cfg)
			a.mainEC2Conn = mockEC2{drerr: errors.New("no regions")}
			raw := tt.raw
			err := a.processEvent(&raw)
			if (err != nil) != tt.wantErr {
				t.Errorf("processEvent() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestProcessEventInstanceBranches(t *testing.T) {
	t.Run("instance state change disabled", func(t *testing.T) {
		a := newMainTestAutoSpotting(t, &Config{DisableEventBasedInstanceReplacement: true})
		err := a.processEventInstance(InstanceStateChangeNotificationCode, "us-east-1", aws.String("i-1"), aws.String("running"))
		if err != nil {
			t.Errorf("processEventInstance() = %v, want nil", err)
		}
	})

	t.Run("instance state change via sqs in disabled region", func(t *testing.T) {
		a := newMainTestAutoSpotting(t, nil)
		a.config.Regions = "eu-west-1"
		a.config.sqsReceiptHandle = "rh-1"
		err := a.processEventInstance(InstanceStateChangeNotificationCode, "us-east-1", aws.String("i-1"), aws.String("running"))
		if err != nil {
			t.Errorf("processEventInstance() = %v, want nil", err)
		}
	})

	t.Run("rebalance recommendation disabled", func(t *testing.T) {
		a := newMainTestAutoSpotting(t, &Config{DisableInstanceRebalanceRecommendation: true})
		err := a.processEventInstance(InstanceRebalanceRecommendationCode, "us-east-1", aws.String("i-1"), nil)
		if err != nil {
			t.Errorf("processEventInstance() = %v, want nil", err)
		}
	})

	t.Run("spot interruption for instance not in autospotting asg", func(t *testing.T) {
		a := newMainTestAutoSpotting(t, &Config{TagFilteringMode: "opt-in", FilterByTags: "spot-enabled=true"})
		stubSpotTermination(t, SpotTermination{
			asSvc: mockASG{dasio: &autoscaling.DescribeAutoScalingInstancesOutput{AutoScalingInstances: []*autoscaling.InstanceDetails{}}},
		})
		err := a.processEventInstance(SpotInstanceInterruptionWarningCode, "us-east-1", aws.String("i-1"), nil)
		if err != nil {
			t.Errorf("processEventInstance() = %v, want nil", err)
		}
	})

	t.Run("spot interruption detaches instance in autospotting asg", func(t *testing.T) {
		a := newMainTestAutoSpotting(t, &Config{
			AutoScalingConfig: AutoScalingConfig{TerminationNotificationAction: "detach"},
			TagFilteringMode:  "opt-in",
			FilterByTags:      "spot-enabled=true",
		})
		stubSpotTermination(t, SpotTermination{
			asSvc: mockASG{
				dasio: &autoscaling.DescribeAutoScalingInstancesOutput{
					AutoScalingInstances: []*autoscaling.InstanceDetails{{AutoScalingGroupName: aws.String("asg1")}},
				},
				dasgo: &autoscaling.DescribeAutoScalingGroupsOutput{
					AutoScalingGroups: []*autoscaling.Group{mainTestASG("asg1")},
				},
				dio: &autoscaling.DetachInstancesOutput{},
			},
			ec2Svc:          mockEC2{dto: &ec2.DeleteTagsOutput{}, tio: &ec2.TerminateInstancesOutput{}},
			SleepMultiplier: 0,
		})
		err := a.processEventInstance(SpotInstanceInterruptionWarningCode, "us-east-1", aws.String("i-1"), nil)
		if err != nil {
			t.Errorf("processEventInstance() = %v, want nil", err)
		}
	})
}

func mainTestCountingConnect(t *testing.T, ec2Conn mockEC2, asgConn mockASG, sqsConn mockSQS, counter *int32) {
	t.Helper()
	orig := connectServices
	connectServices = func(c *connections, region, mainRegion string) {
		atomic.AddInt32(counter, 1)
		c.ec2 = ec2Conn
		c.autoScaling = asgConn
		c.sqs = sqsConn
		c.cloudFormation = mockCloudFormation{
			dso: &cloudformation.DescribeStacksOutput{
				Stacks: []*cloudformation.Stack{{StackStatus: aws.String("CREATE_COMPLETE")}},
			},
		}
		c.region = region
	}
	t.Cleanup(func() { connectServices = orig })
}

func TestProcessRegionsBillingOnly(t *testing.T) {
	a := newMainTestAutoSpotting(t, &Config{BillingOnly: true, Version: "test-version"})
	stubConnectServices(t, mainTestEC2Mock(), mainTestASGMock(), mockSQS{smo: &sqs.SendMessageOutput{}})

	a.processRegions([]string{"us-east-1"})
}

func TestProcessRegionsEnabledRegionWithoutASGs(t *testing.T) {
	a := newMainTestAutoSpotting(t, &Config{Version: "test-version", FilterByTags: "spot-enabled=true"})
	stubConnectServices(t, mainTestEC2Mock(), mainTestASGMock(), mockSQS{smo: &sqs.SendMessageOutput{}})

	a.processRegions([]string{"us-east-1"})
}

func TestProcessRegionsDisabledRegion(t *testing.T) {
	a := newMainTestAutoSpotting(t, &Config{Version: "test-version", Regions: "eu-west-1"})
	stubConnectServices(t, mainTestEC2Mock(), mainTestASGMock(), mockSQS{smo: &sqs.SendMessageOutput{}})

	a.processRegions([]string{"us-east-1"})
}

func TestProcessRegionsStableMeteringSuccess(t *testing.T) {
	a := newMainTestAutoSpotting(t, &Config{Version: "1.0-stable"})
	var counter int32
	mainTestCountingConnect(t, mainTestEC2Mock(), mainTestASGMock(), mockSQS{smo: &sqs.SendMessageOutput{}}, &counter)

	var meteredSavings *float64
	origMeter := meterMarketplaceUsage
	meterMarketplaceUsage = func(savings float64) error {
		v := savings
		meteredSavings = &v
		return nil
	}
	t.Cleanup(func() { meterMarketplaceUsage = origMeter })

	a.processRegions([]string{"us-east-1"})

	if meteredSavings == nil {
		t.Errorf("marketplace metering was not called for stable build")
	}
	// calculateSavings connects once and processRegion connects again when
	// metering succeeds and processing continues.
	if got := atomic.LoadInt32(&counter); got != 2 {
		t.Errorf("connect calls = %d, want 2 (savings + region processing)", got)
	}
}

func TestProcessRegionsStableMeteringFailureStopsProcessing(t *testing.T) {
	a := newMainTestAutoSpotting(t, &Config{Version: "1.0-stable"})
	var counter int32
	mainTestCountingConnect(t, mainTestEC2Mock(), mainTestASGMock(), mockSQS{smo: &sqs.SendMessageOutput{}}, &counter)
	stubMetering(t, errors.New("metering failed"))

	a.processRegions([]string{"us-east-1"})

	if got := atomic.LoadInt32(&counter); got != 1 {
		t.Errorf("connect calls = %d, want 1 (only savings before metering failure)", got)
	}
}

func TestProcessCronEventNoRegions(t *testing.T) {
	a := newMainTestAutoSpotting(t, &Config{Version: "test-version"})
	a.mainEC2Conn = mockEC2{dro: &ec2.DescribeRegionsOutput{}}

	a.ProcessCronEvent()
}

func TestProcessCronEventWithRegionAndFinalRecap(t *testing.T) {
	a := newMainTestAutoSpotting(t, &Config{Version: "test-version"})
	a.mainEC2Conn = mockEC2{dro: &ec2.DescribeRegionsOutput{
		Regions: []*ec2.Region{{RegionName: aws.String("us-east-1")}},
	}}

	ec2Conn := mainTestEC2Mock()
	asgConn := mainTestASGMock()
	sqsConn := mockSQS{smo: &sqs.SendMessageOutput{}}
	orig := connectServices
	var once sync.Once
	connectServices = func(c *connections, region, mainRegion string) {
		once.Do(func() {
			a.config.FinalRecap["us-east-1"] = []string{"replaced i-1"}
		})
		c.ec2 = ec2Conn
		c.autoScaling = asgConn
		c.sqs = sqsConn
		c.cloudFormation = mockCloudFormation{
			dso: &cloudformation.DescribeStacksOutput{
				Stacks: []*cloudformation.Stack{{StackStatus: aws.String("CREATE_COMPLETE")}},
			},
		}
		c.region = region
	}
	t.Cleanup(func() { connectServices = orig })

	a.ProcessCronEvent()

	if got := a.config.FinalRecap["us-east-1"]; len(got) != 1 || got[0] != "replaced i-1" {
		t.Errorf("FinalRecap = %v, want entry for us-east-1", a.config.FinalRecap)
	}
}

func lifecycleDetail(t *testing.T, e CloudTrailEvent) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("marshal cloudtrail event: %v", err)
	}
	return data
}

func TestHandleLifecycleHookEvent(t *testing.T) {
	spotInstance := func(tags map[string]string) *ec2.Instance {
		inst := mainTestInstance("i-123", tags)
		inst.InstanceLifecycle = aws.String(Spot)
		return inst
	}

	tests := []struct {
		name    string
		cfg     *Config
		detail  json.RawMessage
		ec2Mock mockEC2
		asgMock mockASG
		wantErr string
	}{
		{
			name:    "invalid detail json",
			detail:  json.RawMessage("{invalid"),
			ec2Mock: mainTestEC2Mock(),
			asgMock: mainTestASGMock(mainTestASG("asg1")),
			wantErr: "invalid character",
		},
		{
			name:    "unexpected event",
			detail:  lifecycleDetail(t, CloudTrailEvent{EventName: "Other"}),
			ec2Mock: mainTestEC2Mock(),
			asgMock: mainTestASGMock(mainTestASG("asg1")),
			wantErr: "unexpected event",
		},
		{
			name:    "region not enabled",
			cfg:     &Config{Regions: "eu-west-1"},
			detail:  lifecycleDetail(t, validLifecycleEvent()),
			ec2Mock: mainTestEC2Mock(),
			asgMock: mainTestASGMock(mainTestASG("asg1")),
			wantErr: "is not enabled",
		},
		{
			name:    "scan instance error",
			detail:  lifecycleDetail(t, validLifecycleEvent()),
			ec2Mock: func() mockEC2 { m := mainTestEC2Mock(); m.diperr = errors.New("scan boom"); return m }(),
			asgMock: mainTestASGMock(mainTestASG("asg1")),
			wantErr: "scan boom",
		},
		{
			name:    "instance missing",
			detail:  lifecycleDetail(t, validLifecycleEvent()),
			ec2Mock: mainTestEC2Mock(),
			asgMock: mainTestASGMock(mainTestASG("asg1")),
			wantErr: "instance missing",
		},
		{
			name:    "instance already attached is skipped without error",
			detail:  lifecycleDetail(t, validLifecycleEvent()),
			ec2Mock: mainTestEC2Mock(spotInstance(map[string]string{"launched-for-asg": "asg1"})),
			asgMock: mainTestASGMock(mainTestASG("asg1", "i-123")),
		},
		{
			name: "asg name mismatch",
			detail: lifecycleDetail(t, func() CloudTrailEvent {
				e := validLifecycleEvent()
				e.RequestParameters.AutoScalingGroupName = "other-asg"
				return e
			}()),
			ec2Mock: mainTestEC2Mock(spotInstance(map[string]string{"launched-for-asg": "asg1"})),
			asgMock: mainTestASGMock(mainTestASG("asg1")),
			wantErr: "ASG name mismatch",
		},
		{
			name:    "valid unattached spot instance is queued for launch",
			detail:  lifecycleDetail(t, validLifecycleEvent()),
			ec2Mock: mainTestEC2Mock(spotInstance(map[string]string{"launched-for-asg": "asg1"})),
			asgMock: mainTestASGMock(mainTestASG("asg1")),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			if cfg == nil {
				cfg = &Config{FilterByTags: "spot-enabled=true"}
			}
			a := newMainTestAutoSpotting(t, cfg)
			stubConnectServices(t, tt.ec2Mock, tt.asgMock, mockSQS{smo: &sqs.SendMessageOutput{}})

			event := events.CloudWatchEvent{Detail: tt.detail, Region: "us-east-1"}
			err := a.handleLifecycleHookEvent(event)
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("handleLifecycleHookEvent() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("handleLifecycleHookEvent() = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestHandleNewInstanceLaunch(t *testing.T) {
	tests := []struct {
		name    string
		cfg     *Config
		state   string
		ec2Mock mockEC2
		asgMock mockASG
		wantErr string
	}{
		{
			name:    "region not enabled",
			cfg:     &Config{Regions: "eu-west-1"},
			state:   "running",
			ec2Mock: mainTestEC2Mock(),
			asgMock: mainTestASGMock(mainTestASG("asg1")),
			wantErr: "is not enabled",
		},
		{
			name:    "scan instance error",
			state:   "running",
			ec2Mock: func() mockEC2 { m := mainTestEC2Mock(); m.diperr = errors.New("scan boom"); return m }(),
			asgMock: mainTestASGMock(mainTestASG("asg1")),
			wantErr: "scan boom",
		},
		{
			name:    "instance missing",
			state:   "running",
			ec2Mock: mainTestEC2Mock(),
			asgMock: mainTestASGMock(mainTestASG("asg1")),
			wantErr: "instance missing",
		},
		{
			name:    "instance not in running state",
			state:   "pending",
			ec2Mock: mainTestEC2Mock(mainTestInstance("i-1", nil)),
			asgMock: mainTestASGMock(mainTestASG("asg1", "i-1")),
			wantErr: "instance not in running state",
		},
		{
			name:    "running instance that should not be replaced",
			state:   "running",
			ec2Mock: mainTestEC2Mock(mainTestInstance("i-1", nil)),
			asgMock: mainTestASGMock(mainTestASG("asg1", "i-1")),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			if cfg == nil {
				cfg = &Config{FilterByTags: "spot-enabled=true"}
			}
			a := newMainTestAutoSpotting(t, cfg)
			stubConnectServices(t, tt.ec2Mock, tt.asgMock, mockSQS{smo: &sqs.SendMessageOutput{}})

			err := a.handleNewInstanceLaunch("us-east-1", "i-1", tt.state)
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("handleNewInstanceLaunch() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("handleNewInstanceLaunch() = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func mainTestReplacementRegion(t *testing.T, cfg *Config, ec2Conn mockEC2, asgConn mockASG, sqsConn mockSQS, odTags map[string]string) (*AutoSpotting, *region, *instance) {
	t.Helper()
	if cfg == nil {
		cfg = &Config{SQSQueueURL: "https://sqs.example/queue", FilterByTags: "spot-enabled=true"}
	}
	a := newMainTestAutoSpotting(t, cfg)
	r := &region{
		name: "us-east-1",
		conf: cfg,
		services: connections{
			ec2:         ec2Conn,
			autoScaling: asgConn,
			sqs:         sqsConn,
			cloudFormation: mockCloudFormation{
				dso: &cloudformation.DescribeStacksOutput{
					Stacks: []*cloudformation.Stack{{StackStatus: aws.String("CREATE_COMPLETE")}},
				},
			},
		},
	}
	asg := autoScalingGroup{Group: mainTestASG("asg1", "i-od"), name: "asg1", region: r, config: cfg.AutoScalingConfig}
	r.enabledASGs = []autoScalingGroup{asg}

	typeInfo := instanceTypeInformation{
		instanceType:        "t2.micro",
		PhysicalProcessor:   "Intel",
		vCPU:                2,
		memory:              1,
		virtualizationTypes: []string{"HVM"},
		pricing: prices{
			onDemand: 0.0116,
			spot:     map[string]float64{"us-east-1a": 0.005},
		},
	}
	od := &instance{
		Instance: mainTestInstance("i-od", odTags),
		region:   r,
		typeInfo: typeInfo,
	}
	r.instances = makeInstancesWithCatalog(instanceMap{"i-od": od})
	r.instanceTypeInformation = map[string]instanceTypeInformation{"t2.micro": typeInfo}
	return a, r, od
}

func mainTestSpotEC2(id string, tags map[string]string) *ec2.Instance {
	inst := mainTestInstance(id, tags)
	inst.InstanceLifecycle = aws.String(Spot)
	return inst
}

var odGroupTags = map[string]string{"aws:autoscaling:groupName": "asg1"}

func TestHandleNewOnDemandInstanceLaunch(t *testing.T) {
	t.Run("instance that should not be replaced is skipped", func(t *testing.T) {
		a, r, od := mainTestReplacementRegion(t, nil, mainTestEC2Mock(), mainTestASGMock(mainTestASG("asg1", "i-od")), mockSQS{smo: &sqs.SendMessageOutput{}}, nil)
		if err := a.handleNewOnDemandInstanceLaunch(r, od); err != nil {
			t.Errorf("handleNewOnDemandInstanceLaunch() = %v, want nil", err)
		}
	})

	t.Run("replacement candidate without sqs handle queues launch message", func(t *testing.T) {
		a, r, od := mainTestReplacementRegion(t, nil, mainTestEC2Mock(), mainTestASGMock(mainTestASG("asg1", "i-od")), mockSQS{smo: &sqs.SendMessageOutput{}}, odGroupTags)
		if err := a.handleNewOnDemandInstanceLaunch(r, od); err != nil {
			t.Errorf("handleNewOnDemandInstanceLaunch() = %v, want nil", err)
		}
	})

	t.Run("sqs send failure is returned", func(t *testing.T) {
		a, r, od := mainTestReplacementRegion(t, nil, mainTestEC2Mock(), mainTestASGMock(mainTestASG("asg1", "i-od")), mockSQS{smerr: errors.New("sqs boom")}, odGroupTags)
		err := a.handleNewOnDemandInstanceLaunch(r, od)
		if err == nil || !strings.Contains(err.Error(), "sqs boom") {
			t.Errorf("handleNewOnDemandInstanceLaunch() = %v, want sqs boom", err)
		}
	})

	t.Run("existing unattached spot instance is swapped in", func(t *testing.T) {
		cfg := &Config{SQSQueueURL: "https://sqs.example/queue", FilterByTags: "spot-enabled=true", sqsReceiptHandle: "rh-1"}
		dioOD := mainTestInstance("i-od", odGroupTags)
		dioSpot := mainTestSpotEC2("i-spot", map[string]string{"launched-for-asg": "asg1", "launched-for-replacing-instance": "i-od"})
		a, r, od := mainTestReplacementRegion(t, cfg, mainTestEC2Mock(dioOD, dioSpot), mainTestASGMock(mainTestASG("asg1", "i-od")), mockSQS{smo: &sqs.SendMessageOutput{}, dmo: &sqs.DeleteMessageOutput{}}, odGroupTags)
		if err := a.handleNewOnDemandInstanceLaunch(r, od); err != nil {
			t.Errorf("handleNewOnDemandInstanceLaunch() = %v, want nil", err)
		}
	})

	t.Run("spot instance without replacement target fails swap", func(t *testing.T) {
		cfg := &Config{SQSQueueURL: "https://sqs.example/queue", FilterByTags: "spot-enabled=true", sqsReceiptHandle: "rh-1"}
		dioOD := mainTestInstance("i-od", odGroupTags)
		dioSpot := mainTestSpotEC2("i-spot", map[string]string{"launched-for-asg": "asg1"})
		a, r, od := mainTestReplacementRegion(t, cfg, mainTestEC2Mock(dioOD, dioSpot), mainTestASGMock(mainTestASG("asg1", "i-od")), mockSQS{smo: &sqs.SendMessageOutput{}, dmo: &sqs.DeleteMessageOutput{}}, odGroupTags)
		err := a.handleNewOnDemandInstanceLaunch(r, od)
		if err == nil || !strings.Contains(err.Error(), "couldn't find target") {
			t.Errorf("handleNewOnDemandInstanceLaunch() = %v, want couldn't find target", err)
		}
	})

	t.Run("waiting for spot instance failure is returned", func(t *testing.T) {
		cfg := &Config{SQSQueueURL: "https://sqs.example/queue", FilterByTags: "spot-enabled=true", sqsReceiptHandle: "rh-1"}
		dioOD := mainTestInstance("i-od", odGroupTags)
		dioSpot := mainTestSpotEC2("i-spot", map[string]string{"launched-for-asg": "asg1", "launched-for-replacing-instance": "i-od"})
		ec2Conn := mainTestEC2Mock(dioOD, dioSpot)
		ec2Conn.wuirerr = errors.New("wait boom")
		a, r, od := mainTestReplacementRegion(t, cfg, ec2Conn, mainTestASGMock(mainTestASG("asg1", "i-od")), mockSQS{smo: &sqs.SendMessageOutput{}, dmo: &sqs.DeleteMessageOutput{}}, odGroupTags)
		err := a.handleNewOnDemandInstanceLaunch(r, od)
		if err == nil || !strings.Contains(err.Error(), "wait boom") {
			t.Errorf("handleNewOnDemandInstanceLaunch() = %v, want wait boom", err)
		}
	})

	t.Run("launch spot replacement failure is returned", func(t *testing.T) {
		cfg := &Config{SQSQueueURL: "https://sqs.example/queue", FilterByTags: "spot-enabled=true", sqsReceiptHandle: "rh-1"}
		dioOD := mainTestInstance("i-od", odGroupTags)
		ec2Conn := mainTestEC2Mock(dioOD)
		ec2Conn.clterr = errors.New("lt boom")
		a, r, od := mainTestReplacementRegion(t, cfg, ec2Conn, mainTestASGMock(mainTestASG("asg1", "i-od")), mockSQS{smo: &sqs.SendMessageOutput{}, dmo: &sqs.DeleteMessageOutput{}}, odGroupTags)
		err := a.handleNewOnDemandInstanceLaunch(r, od)
		if err == nil || !strings.Contains(err.Error(), "lt boom") {
			t.Errorf("handleNewOnDemandInstanceLaunch() = %v, want lt boom", err)
		}
	})

	t.Run("new spot instance is launched and swapped in", func(t *testing.T) {
		cfg := &Config{SQSQueueURL: "https://sqs.example/queue", FilterByTags: "spot-enabled=true", sqsReceiptHandle: "rh-1"}
		dioOD := mainTestInstance("i-od", odGroupTags)
		dioSpot := mainTestSpotEC2("i-spot-new", map[string]string{"launched-for-replacing-instance": "i-od"})
		ec2Conn := mainTestEC2Mock(dioOD, dioSpot)
		ec2Conn.cfo = &ec2.CreateFleetOutput{
			Instances: []*ec2.CreateFleetInstance{{InstanceIds: []*string{aws.String("i-spot-new")}}},
		}
		a, r, od := mainTestReplacementRegion(t, cfg, ec2Conn, mainTestASGMock(mainTestASG("asg1", "i-od")), mockSQS{smo: &sqs.SendMessageOutput{}, dmo: &sqs.DeleteMessageOutput{}}, odGroupTags)
		if err := a.handleNewOnDemandInstanceLaunch(r, od); err != nil {
			t.Errorf("handleNewOnDemandInstanceLaunch() = %v, want nil", err)
		}
	})
}

func TestHandleNewSpotInstanceLaunch(t *testing.T) {
	spotInstanceFor := func(r *region, tags map[string]string, typeInfo instanceTypeInformation) *instance {
		return &instance{Instance: mainTestSpotEC2("i-spot", tags), region: r, typeInfo: typeInfo}
	}

	t.Run("already attached spot instance is skipped", func(t *testing.T) {
		a, r, od := mainTestReplacementRegion(t, nil, mainTestEC2Mock(), mainTestASGMock(mainTestASG("asg1", "i-od")), mockSQS{smo: &sqs.SendMessageOutput{}}, odGroupTags)
		spot := spotInstanceFor(r, nil, od.typeInfo)
		if err := a.handleNewSpotInstanceLaunch(r, spot); err != nil {
			t.Errorf("handleNewSpotInstanceLaunch() = %v, want nil", err)
		}
	})

	t.Run("unattached spot instance is swapped in", func(t *testing.T) {
		cfg := &Config{SQSQueueURL: "https://sqs.example/queue", FilterByTags: "spot-enabled=true", sqsReceiptHandle: "rh-1"}
		dioOD := mainTestInstance("i-od", odGroupTags)
		a, r, od := mainTestReplacementRegion(t, cfg, mainTestEC2Mock(dioOD), mainTestASGMock(mainTestASG("asg1", "i-od")), mockSQS{smo: &sqs.SendMessageOutput{}, dmo: &sqs.DeleteMessageOutput{}}, odGroupTags)
		spot := spotInstanceFor(r, map[string]string{"launched-for-asg": "asg1", "launched-for-replacing-instance": "i-od"}, od.typeInfo)
		if err := a.handleNewSpotInstanceLaunch(r, spot); err != nil {
			t.Errorf("handleNewSpotInstanceLaunch() = %v, want nil", err)
		}
	})

	t.Run("unattached spot instance without replacement target fails", func(t *testing.T) {
		cfg := &Config{SQSQueueURL: "https://sqs.example/queue", FilterByTags: "spot-enabled=true", sqsReceiptHandle: "rh-1"}
		dioOD := mainTestInstance("i-od", odGroupTags)
		a, r, od := mainTestReplacementRegion(t, cfg, mainTestEC2Mock(dioOD), mainTestASGMock(mainTestASG("asg1", "i-od")), mockSQS{smo: &sqs.SendMessageOutput{}, dmo: &sqs.DeleteMessageOutput{}}, odGroupTags)
		spot := spotInstanceFor(r, map[string]string{"launched-for-asg": "asg1"}, od.typeInfo)
		err := a.handleNewSpotInstanceLaunch(r, spot)
		if err == nil || !strings.Contains(err.Error(), "couldn't find target") {
			t.Errorf("handleNewSpotInstanceLaunch() = %v, want couldn't find target", err)
		}
	})
}

// failSecondCallASG fails DescribeAutoScalingInstances from the second call
// onwards, so IsInAutoSpottingASG succeeds but executeAction then errors.
type failSecondCallASG struct {
	mockASG
	calls *int32
}

func (m failSecondCallASG) DescribeAutoScalingInstances(*autoscaling.DescribeAutoScalingInstancesInput) (*autoscaling.DescribeAutoScalingInstancesOutput, error) {
	if atomic.AddInt32(m.calls, 1) > 1 {
		return nil, errors.New("boom on second call")
	}
	return m.dasio, nil
}

func TestProcessEventInstanceExecuteActionError(t *testing.T) {
	a := newMainTestAutoSpotting(t, &Config{
		AutoScalingConfig: AutoScalingConfig{TerminationNotificationAction: "detach"},
		TagFilteringMode:  "opt-in",
		FilterByTags:      "spot-enabled=true",
	})
	var calls int32
	stubSpotTermination(t, SpotTermination{
		asSvc: failSecondCallASG{
			mockASG: mockASG{
				dasio: &autoscaling.DescribeAutoScalingInstancesOutput{
					AutoScalingInstances: []*autoscaling.InstanceDetails{{AutoScalingGroupName: aws.String("asg1")}},
				},
				dasgo: &autoscaling.DescribeAutoScalingGroupsOutput{
					AutoScalingGroups: []*autoscaling.Group{mainTestASG("asg1")},
				},
			},
			calls: &calls,
		},
		ec2Svc: mockEC2{},
	})

	err := a.processEventInstance(SpotInstanceInterruptionWarningCode, "us-east-1", aws.String("i-1"), nil)
	if err == nil || !strings.Contains(err.Error(), "boom on second call") {
		t.Errorf("processEventInstance() = %v, want boom on second call", err)
	}
}

func TestHandleNewInstanceLaunchReturnsOnDemandError(t *testing.T) {
	a := newMainTestAutoSpotting(t, &Config{FilterByTags: "spot-enabled=true"})
	od := mainTestInstance("i-1", map[string]string{"aws:autoscaling:groupName": "asg1"})
	stubConnectServices(t, mainTestEC2Mock(od), mainTestASGMock(mainTestASG("asg1", "i-1")), mockSQS{smerr: errors.New("sqs boom")})

	err := a.handleNewInstanceLaunch("us-east-1", "i-1", "running")
	if err == nil || !strings.Contains(err.Error(), "sqs boom") {
		t.Errorf("handleNewInstanceLaunch() = %v, want sqs boom", err)
	}
}

func TestHandleNewInstanceLaunchViaSQSFullFlow(t *testing.T) {
	cfg := &Config{FilterByTags: "spot-enabled=true", SQSQueueURL: "https://sqs.example/queue", sqsReceiptHandle: "rh-1"}
	a := newMainTestAutoSpotting(t, cfg)
	od := mainTestInstance("i-1", map[string]string{"aws:autoscaling:groupName": "asg1"})
	spot := mainTestSpotEC2("i-spot", map[string]string{"launched-for-asg": "asg1", "launched-for-replacing-instance": "i-1"})
	stubConnectServices(t, mainTestEC2Mock(od, spot), mainTestASGMock(mainTestASG("asg1", "i-1")), mockSQS{smo: &sqs.SendMessageOutput{}, dmo: &sqs.DeleteMessageOutput{}})

	if err := a.handleNewInstanceLaunch("us-east-1", "i-1", "running"); err != nil {
		t.Errorf("handleNewInstanceLaunch() = %v, want nil", err)
	}
}

func TestHandleNewOnDemandScanErrors(t *testing.T) {
	cfg := &Config{SQSQueueURL: "https://sqs.example/queue", FilterByTags: "spot-enabled=true", sqsReceiptHandle: "rh-1"}
	dioOD := mainTestInstance("i-od", odGroupTags)
	dioSpot := mainTestSpotEC2("i-spot", map[string]string{"launched-for-asg": "asg1", "launched-for-replacing-instance": "i-od"})
	ec2Conn := mainTestEC2Mock(dioOD, dioSpot)
	ec2Conn.diperr = errors.New("scan boom")
	a, r, od := mainTestReplacementRegion(t, cfg, ec2Conn, mainTestASGMock(mainTestASG("asg1", "i-od")), mockSQS{smo: &sqs.SendMessageOutput{}, dmo: &sqs.DeleteMessageOutput{}}, odGroupTags)

	err := a.handleNewOnDemandInstanceLaunch(r, od)
	if err == nil || !strings.Contains(err.Error(), "scan boom") {
		t.Errorf("handleNewOnDemandInstanceLaunch() = %v, want scan boom", err)
	}
}

func TestHandleNewOnDemandNilSpotID(t *testing.T) {
	cfg := &Config{SQSQueueURL: "https://sqs.example/queue", FilterByTags: "spot-enabled=true", sqsReceiptHandle: "rh-1"}
	dioOD := mainTestInstance("i-od", odGroupTags)
	ec2Conn := mainTestEC2Mock(dioOD)
	ec2Conn.cfo = &ec2.CreateFleetOutput{
		Instances: []*ec2.CreateFleetInstance{{InstanceIds: []*string{nil}}},
	}
	a, r, od := mainTestReplacementRegion(t, cfg, ec2Conn, mainTestASGMock(mainTestASG("asg1", "i-od")), mockSQS{smo: &sqs.SendMessageOutput{}, dmo: &sqs.DeleteMessageOutput{}}, odGroupTags)

	err := a.handleNewOnDemandInstanceLaunch(r, od)
	if err == nil || !strings.Contains(err.Error(), "no spot instance found") {
		t.Errorf("handleNewOnDemandInstanceLaunch() = %v, want no spot instance found", err)
	}
}

func TestHandleNewInstanceLaunchViaSQSSpotError(t *testing.T) {
	cfg := &Config{FilterByTags: "spot-enabled=true", SQSQueueURL: "https://sqs.example/queue", sqsReceiptHandle: "rh-1"}
	a := newMainTestAutoSpotting(t, cfg)
	spot := mainTestSpotEC2("i-1", map[string]string{"launched-for-asg": "asg1"})
	stubConnectServices(t, mainTestEC2Mock(spot), mainTestASGMock(mainTestASG("asg1")), mockSQS{smo: &sqs.SendMessageOutput{}, dmo: &sqs.DeleteMessageOutput{}})

	err := a.handleNewInstanceLaunch("us-east-1", "i-1", "running")
	if err == nil || !strings.Contains(err.Error(), "couldn't find target") {
		t.Errorf("handleNewInstanceLaunch() = %v, want couldn't find target", err)
	}
}
