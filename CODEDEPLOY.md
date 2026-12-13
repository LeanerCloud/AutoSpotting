# Use AutoSpotting with AWS CodeDeploy

## CodeDeploy Limitations

- Doesn't work on spot instances natively
- Doesn't work on instances that aren't booted by the autoscaling group

## Why this method

This method is to allow for AutoSpotting and spot instances to work around the
limitations of CodeDeploy and get our code on newly booted spot instances

## CodeDeploy Console

- Setup the AWS CodeDeploy Deployment Groups to use Tag Groups
- Groups should be based around the autoscaling groups you plan to use
- For example:
  - Environment:staging
  - Product:nginx
  - Role:web

## Instance AMI Scripts

### get-meta

- This file will be sourced into our deployment script
  - [get-meta](https://gist.github.com/cristim/82fc6bfe56c67a22ee264a0e3b655df5)
  - Save this file to /usr/bin/get-meta on the AMI to be used

### check-codedeploy

- A simple version of a deployment script that is ran on-boot
- This file will need to be deployed to the same AMI
  - [check-codedeploy](https://gist.github.com/cristim/7e9cd403fbf38aee18c4fb6a30bcef0a)
- If you are using Amazon Linux saving this file to `/etc/rc3.d/S99deploycode`
  - This will make run it after all networking components are available

## Delaying the attach until the deployment has finished

By default AutoSpotting attaches a newly launched Spot instance to its
AutoScaling group as soon as the instance is running. Attaching the instance
also registers it with any load balancer or target group configured on the
group, so if a CodeDeploy deployment (or any other slow on-boot setup) is
still in progress, the instance can fail the load balancer health checks and
be terminated by AutoScaling before it ever starts serving traffic.

The `instance_attach_delay` option makes AutoSpotting wait before attaching
the instance, giving the on-instance deployment time to finish first:

- Globally, with the `-instance_attach_delay` command line flag (or the
  `INSTANCE_ATTACH_DELAY` environment variable, or the `InstanceAttachDelay`
  CloudFormation parameter), which takes a number of seconds:

  ```sh
  ./AutoSpotting --instance_attach_delay 300
  ```

- Or per AutoScaling group only, with the
  `autospotting_instance_attach_delay` tag set on the group to a number of
  seconds:

  ```
  autospotting_instance_attach_delay=300
  ```

Notes:

- The default is `0`, which attaches the instance immediately and preserves
  the previous behaviour.
- This is a fixed wait, not a poll of the CodeDeploy deployment state, so
  the value should be at least as long as your typical deployment takes on a
  new instance.
- Keep the value well below the Lambda function timeout (900 seconds by
  default), especially when combined with other waits in the same run.
  When running in Lambda, AutoSpotting checks the remaining invocation time
  before changing any AutoScaling group state: if the delay plus the time
  needed for the remaining attach/terminate work would not fit into the
  current invocation, the replacement is deferred (the spot instance is
  left unattached and the triggering SQS message is redelivered) and
  retried on a later invocation instead of being killed mid-replacement.
- A non-zero AutoScaling group health check grace period is still
  recommended as a safety net, and should be at least as long as the delay.
