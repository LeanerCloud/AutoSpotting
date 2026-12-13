// Copyright (c) 2016-2022 Cristian Măgherușan-Stanciu
// Licensed under the Open Software License version 3.0

// This stores a bunch of sessions to various AWS APIs, in order to avoid
// connecting to them over and over again.

package autospotting

import (
	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/autoscaling"
	"github.com/aws/aws-sdk-go/service/autoscaling/autoscalingiface"
	"github.com/aws/aws-sdk-go/service/cloudformation"
	"github.com/aws/aws-sdk-go/service/cloudformation/cloudformationiface"
	"github.com/aws/aws-sdk-go/service/codedeploy"
	"github.com/aws/aws-sdk-go/service/codedeploy/codedeployiface"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/ec2/ec2iface"
	"github.com/aws/aws-sdk-go/service/lambda"
	"github.com/aws/aws-sdk-go/service/lambda/lambdaiface"
	"github.com/aws/aws-sdk-go/service/sqs"
	"github.com/aws/aws-sdk-go/service/sqs/sqsiface"
)

type connections struct {
	session        *session.Session
	autoScaling    autoscalingiface.AutoScalingAPI
	ec2            ec2iface.EC2API
	cloudFormation cloudformationiface.CloudFormationAPI
	lambda         lambdaiface.LambdaAPI
	sqs            sqsiface.SQSAPI
	codedeploy     codedeployiface.CodeDeployAPI
	region         string
}

func (c *connections) setSession(region string) {
	c.session = session.Must(
		session.NewSession(&aws.Config{Region: aws.String(region)}))
}

// connectServices creates the AWS service clients for a region. It is a
// package-level variable so that tests can substitute fake clients instead
// of real AWS connections.
var connectServices = func(c *connections, region, mainRegion string) {
	c.connect(region, mainRegion)
}

func (c *connections) connect(region, mainRegion string) {

	debug.Println("Creating service connections in", region)

	if c.session == nil {
		c.setSession(region)
	}

	// Only create clients that are not already configured. Reusing an
	// existing client is a no-op in production (the session is unchanged)
	// and allows tests to inject fake clients.
	if c.autoScaling == nil {
		c.autoScaling = autoscaling.New(c.session)
	}
	if c.ec2 == nil {
		c.ec2 = ec2.New(c.session)
	}
	if c.cloudFormation == nil {
		c.cloudFormation = cloudformation.New(c.session)
	}
	if c.lambda == nil {
		c.lambda = lambda.New(c.session)
	}
	if c.sqs == nil {
		c.sqs = sqs.New(c.session, aws.NewConfig().WithRegion(mainRegion))
	}
	if c.codedeploy == nil {
		c.codedeploy = codedeploy.New(c.session)
	}
	c.region = region

	debug.Println("Created service connections in", region)
}
