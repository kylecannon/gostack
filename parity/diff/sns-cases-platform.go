package main

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sns"
)

// snsPlatformCases cover platform applications and endpoints, in a region of
// their own since ListPlatformApplications lists the whole region.
func snsPlatformCases() []*Case {
	const appName = "app-diff"

	appARN := "arn:aws:sns:" + regionPlatform + ":" + account + ":app/GCM/" + appName

	return []*Case{{
		Name: "sns/platform/applications",
		Body: func(ctx context.Context, s *Session) {
			createApp := inRegion(regionPlatform, s.side.sns.CreatePlatformApplication)
			getApp := inRegion(regionPlatform, s.side.sns.GetPlatformApplicationAttributes)
			setApp := inRegion(regionPlatform, s.side.sns.SetPlatformApplicationAttributes)
			listApps := inRegion(regionPlatform, s.side.sns.ListPlatformApplications)
			createEP := inRegion(regionPlatform, s.side.sns.CreatePlatformEndpoint)
			getEP := inRegion(regionPlatform, s.side.sns.GetEndpointAttributes)
			setEP := inRegion(regionPlatform, s.side.sns.SetEndpointAttributes)
			listEPs := inRegion(regionPlatform, s.side.sns.ListEndpointsByPlatformApplication)
			deleteEP := inRegion(regionPlatform, s.side.sns.DeleteEndpoint)

			_, _ = call(ctx, s, "ListPlatformApplications", &sns.ListPlatformApplicationsInput{}, listApps)

			for _, in := range []*sns.CreatePlatformApplicationInput{
				{Name: aws.String(appName), Platform: aws.String("GCM"), Attributes: map[string]string{"PlatformCredential": "key"}},
				{Name: aws.String(appName), Platform: aws.String("GCM"), Attributes: map[string]string{"PlatformCredential": "key"}},
				{Name: aws.String("app-apns"), Platform: aws.String("APNS"), Attributes: map[string]string{"PlatformCredential": "c"}},
				{Name: aws.String("app-bogus"), Platform: aws.String("BOGUS"), Attributes: map[string]string{"PlatformCredential": "c"}},
				{Name: aws.String("app-noattrs"), Platform: aws.String("GCM")},
				{Name: aws.String("bad name!"), Platform: aws.String("GCM"), Attributes: map[string]string{"PlatformCredential": "c"}},
				{Platform: aws.String("GCM"), Attributes: map[string]string{"PlatformCredential": "c"}},
			} {
				_, _ = call(ctx, s, "CreatePlatformApplication", in, createApp)
			}

			_, _ = call(ctx, s, "GetPlatformApplicationAttributes",
				&sns.GetPlatformApplicationAttributesInput{PlatformApplicationArn: aws.String(appARN)}, getApp)
			_, _ = call(ctx, s, "SetPlatformApplicationAttributes", &sns.SetPlatformApplicationAttributesInput{
				PlatformApplicationArn: aws.String(appARN),
				Attributes:             map[string]string{"EventEndpointCreated": "arn:aws:sns:x", "Nope": "1"},
			}, setApp)
			_, _ = call(ctx, s, "GetPlatformApplicationAttributes",
				&sns.GetPlatformApplicationAttributesInput{PlatformApplicationArn: aws.String(appARN + "-missing")}, getApp)
			_, _ = call(ctx, s, "ListPlatformApplications", &sns.ListPlatformApplicationsInput{}, listApps)

			ep, _ := call(ctx, s, "CreatePlatformEndpoint", &sns.CreatePlatformEndpointInput{
				PlatformApplicationArn: aws.String(appARN), Token: aws.String("device-1"),
				CustomUserData: aws.String("user"),
			}, createEP)
			_, _ = call(ctx, s, "CreatePlatformEndpoint", &sns.CreatePlatformEndpointInput{
				PlatformApplicationArn: aws.String(appARN), Token: aws.String("device-1"),
			}, createEP)
			_, _ = call(ctx, s, "CreatePlatformEndpoint", &sns.CreatePlatformEndpointInput{
				PlatformApplicationArn: aws.String(appARN), Token: aws.String("device-1"),
				CustomUserData: aws.String("other"),
			}, createEP)
			_, _ = call(ctx, s, "CreatePlatformEndpoint", &sns.CreatePlatformEndpointInput{
				PlatformApplicationArn: aws.String(appARN),
			}, createEP)
			_, _ = call(ctx, s, "CreatePlatformEndpoint", &sns.CreatePlatformEndpointInput{
				PlatformApplicationArn: aws.String(appARN + "-missing"), Token: aws.String("t"),
			}, createEP)

			epARN := aws.String("arn:aws:sns:" + regionPlatform + ":" + account + ":endpoint/GCM/" + appName + "/none")
			if ep != nil && ep.EndpointArn != nil {
				epARN = ep.EndpointArn
			}

			_, _ = call(ctx, s, "GetEndpointAttributes", &sns.GetEndpointAttributesInput{EndpointArn: epARN}, getEP)
			_, _ = call(ctx, s, "SetEndpointAttributes", &sns.SetEndpointAttributesInput{
				EndpointArn: epARN, Attributes: map[string]string{"Enabled": "false", "CustomUserData": "u2"},
			}, setEP)
			_, _ = call(ctx, s, "GetEndpointAttributes", &sns.GetEndpointAttributesInput{EndpointArn: epARN}, getEP)
			_, _ = call(ctx, s, "Publish", &sns.PublishInput{TargetArn: epARN, Message: aws.String("m")},
				inRegion(regionPlatform, s.side.sns.Publish))
			_, _ = call(ctx, s, "ListEndpointsByPlatformApplication",
				&sns.ListEndpointsByPlatformApplicationInput{PlatformApplicationArn: aws.String(appARN)}, listEPs)
			_, _ = call(ctx, s, "DeleteEndpoint", &sns.DeleteEndpointInput{EndpointArn: epARN}, deleteEP)
			_, _ = call(ctx, s, "DeleteEndpoint", &sns.DeleteEndpointInput{EndpointArn: epARN}, deleteEP)
			_, _ = call(ctx, s, "GetEndpointAttributes", &sns.GetEndpointAttributesInput{EndpointArn: epARN}, getEP)
		},
		Teardown: func(ctx context.Context, s *Session) {
			del := inRegion(regionPlatform, s.side.sns.DeletePlatformApplication)
			for _, name := range []string{"GCM/" + appName, "APNS/app-apns", "GCM/app-noattrs"} {
				_, _ = call(ctx, s, "DeletePlatformApplication", &sns.DeletePlatformApplicationInput{
					PlatformApplicationArn: aws.String("arn:aws:sns:" + regionPlatform + ":" + account + ":app/" + name),
				}, del)
			}
		},
	}}
}

// snsSMSCases cover the SMS attributes and the opt-out list, in a region of
// their own since the attributes belong to the region.
func snsSMSCases() []*Case {
	return []*Case{{
		Name: "sns/sms/attributes",
		Body: func(ctx context.Context, s *Session) {
			get := inRegion(regionSMS, s.side.sns.GetSMSAttributes)
			set := inRegion(regionSMS, s.side.sns.SetSMSAttributes)

			_, _ = call(ctx, s, "GetSMSAttributes", &sns.GetSMSAttributesInput{}, get)
			_, _ = call(ctx, s, "SetSMSAttributes", &sns.SetSMSAttributesInput{
				Attributes: map[string]string{"DefaultSenderID": "gostack", "DefaultSMSType": "Transactional"},
			}, set)
			_, _ = call(ctx, s, "SetSMSAttributes", &sns.SetSMSAttributesInput{
				Attributes: map[string]string{"DefaultSMSType": "Neither"},
			}, set)
			_, _ = call(ctx, s, "SetSMSAttributes", &sns.SetSMSAttributesInput{}, set)
			_, _ = call(ctx, s, "GetSMSAttributes", &sns.GetSMSAttributesInput{}, get)
			_, _ = call(ctx, s, "GetSMSAttributes", &sns.GetSMSAttributesInput{Attributes: []string{"DefaultSMSType", "Nope"}}, get)
		},
	}, {
		Name: "sns/sms/opt-out",
		Body: func(ctx context.Context, s *Session) {
			check := func(n *string) {
				_, _ = call(ctx, s, "CheckIfPhoneNumberIsOptedOut",
					&sns.CheckIfPhoneNumberIsOptedOutInput{PhoneNumber: n}, s.side.sns.CheckIfPhoneNumberIsOptedOut)
			}
			check(aws.String("+15555550100"))
			check(aws.String("not-a-number"))
			check(nil)
			_, _ = call(ctx, s, "ListPhoneNumbersOptedOut", &sns.ListPhoneNumbersOptedOutInput{},
				s.side.sns.ListPhoneNumbersOptedOut)
			_, _ = call(ctx, s, "OptInPhoneNumber", &sns.OptInPhoneNumberInput{PhoneNumber: aws.String("+15555550100")},
				s.side.sns.OptInPhoneNumber)
			_, _ = call(ctx, s, "OptInPhoneNumber", &sns.OptInPhoneNumberInput{}, s.side.sns.OptInPhoneNumber)
			_, _ = call(ctx, s, "Publish", &sns.PublishInput{PhoneNumber: aws.String("+15555550100"), Message: aws.String("m")},
				s.side.sns.Publish)
			_, _ = call(ctx, s, "Publish", &sns.PublishInput{PhoneNumber: aws.String("bad"), Message: aws.String("m")},
				s.side.sns.Publish)
		},
	}}
}
