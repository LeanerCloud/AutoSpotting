// Copyright (c) 2016-2022 Cristian Măgherușan-Stanciu
// Licensed under the Open Software License version 3.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/ioutil"
	"log"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/ec2/ec2iface"
)

// saveMainGlobals restores the package-level state mutated by main() based
// tests, and silences the standard logger for the duration of the test.
func saveMainGlobals(t *testing.T) {
	t.Helper()
	origConf := conf
	origEventFile := eventFile
	origWriter := log.Writer()
	log.SetOutput(ioutil.Discard)
	t.Cleanup(func() {
		conf = origConf
		eventFile = origEventFile
		log.SetOutput(origWriter)
	})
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

// disableAWS prevents the AWS SDK credential chain from finding real
// credentials or the instance metadata service, so calls made by the code
// under test fail fast with a no-credentials error instead of reaching AWS.
// It only isolates clients created during a test: the client created by
// init() has already captured any container/web-identity credentials from
// the environment, so nil-event tests must also stub it (see
// stubMainEC2Conn).
func disableAWS(t *testing.T) {
	t.Helper()
	mainTestSetEnv(t, "AWS_EC2_METADATA_DISABLED", "true", false)
	mainTestSetEnv(t, "AWS_SHARED_CREDENTIALS_FILE", os.DevNull, false)
	mainTestSetEnv(t, "AWS_CONFIG_FILE", os.DevNull, false)
	for _, key := range []string{
		"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN",
		"AWS_PROFILE", "AWS_DEFAULT_PROFILE",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI",
		"AWS_WEB_IDENTITY_TOKEN_FILE",
	} {
		mainTestSetEnv(t, key, "", true)
	}
}

// regionsErrorEC2 stubs the EC2 client so that DescribeRegions, the first
// AWS call on the nil-event (cron) path, fails without reaching AWS.
type regionsErrorEC2 struct {
	ec2iface.EC2API
}

func (regionsErrorEC2) DescribeRegions(*ec2.DescribeRegionsInput) (*ec2.DescribeRegionsOutput, error) {
	return nil, errors.New("DescribeRegions stubbed by test")
}

// stubMainEC2Conn replaces the init-time EC2 client on as with a stub whose
// DescribeRegions returns an error, restoring the original client afterwards.
// disableAWS cannot stop the init-time client from using credentials captured
// when it was created (e.g. container credentials or a web identity token in
// an ECS/EKS test runner), so nil-event tests must not send requests through it.
func stubMainEC2Conn(t *testing.T) {
	t.Helper()
	orig := as.SetMainEC2Conn(regionsErrorEC2{})
	t.Cleanup(func() { as.SetMainEC2Conn(orig) })
}

func TestInitDefaults(t *testing.T) {
	if as == nil {
		t.Errorf("as is nil after init, want initialized AutoSpotting")
	}
	if conf.Version != Version {
		t.Errorf("conf.Version = %q, want %q", conf.Version, Version)
	}
	if conf.SavingsCut != 0 {
		t.Errorf("conf.SavingsCut parsed from %q = %v, want 0", SavingsCut, conf.SavingsCut)
	}
	if conf.MainRegion == "" {
		t.Errorf("conf.MainRegion is empty after init")
	}
}

func TestHandlerInvalidEvent(t *testing.T) {
	saveMainGlobals(t)
	Handler(context.Background(), json.RawMessage("{invalid"))
}

func TestEventHandlerNilEvent(t *testing.T) {
	saveMainGlobals(t)
	disableAWS(t)
	stubMainEC2Conn(t)
	eventHandler(nil)
}

func TestMainLambdaBranch(t *testing.T) {
	saveMainGlobals(t)
	mainTestSetEnv(t, "AWS_LAMBDA_FUNCTION_NAME", "test-function", false)
	conf.EventFile = ""

	origLambdaStart := lambdaStart
	t.Cleanup(func() { lambdaStart = origLambdaStart })

	called := false
	var capturedHandler interface{}
	lambdaStart = func(handler interface{}) {
		called = true
		capturedHandler = handler
	}

	main()

	if !called {
		t.Errorf("lambdaStart was not called when running from Lambda")
	}
	if capturedHandler == nil {
		t.Errorf("lambdaStart received nil handler")
	}
}

func TestMainEventFileBranch(t *testing.T) {
	saveMainGlobals(t)
	mainTestSetEnv(t, "AWS_LAMBDA_FUNCTION_NAME", "", true)

	f, err := ioutil.TempFile("", "autospotting-event-*.json")
	if err != nil {
		t.Fatalf("create temp event file: %v", err)
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.WriteString("{invalid"); err != nil {
		t.Fatalf("write temp event file: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close temp event file: %v", err)
	}

	conf.EventFile = f.Name()
	main()

	if eventFile != f.Name() {
		t.Errorf("eventFile = %q, want %q", eventFile, f.Name())
	}
}

func TestMainNoEventBranch(t *testing.T) {
	saveMainGlobals(t)
	disableAWS(t)
	stubMainEC2Conn(t)
	mainTestSetEnv(t, "AWS_LAMBDA_FUNCTION_NAME", "", true)
	conf.EventFile = ""

	main()
}

func TestMainMissingEventFileExits(t *testing.T) {
	if os.Getenv("AUTOSPOTTING_TEST_MISSING_EVENT_FILE") == "1" {
		conf.EventFile = "/nonexistent/autospotting-event.json"
		main()
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestMainMissingEventFileExits$")
	env := []string{"AUTOSPOTTING_TEST_MISSING_EVENT_FILE=1"}
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "AWS_LAMBDA_FUNCTION_NAME=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = env

	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("child process succeeded, want log.Fatal exit; output:\n%s", out)
	}
	if !strings.Contains(string(out), "/nonexistent/autospotting-event.json") {
		t.Errorf("child output does not mention missing event file:\n%s", out)
	}
}
