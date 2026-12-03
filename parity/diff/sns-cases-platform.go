package main

import (
	"cmp"
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sns"
)

// appName is the platform application both sides create and the endpoints
// belong to.
const appName = "app-diff"

// platformARN is the ARN of the platform application platform/name in the
// platform cases' region.
func platformARN(platform, name string) string {
	return "arn:aws:sns:" + regionPlatform + ":" + account + ":app/" + platform + "/" + name
}

// snsPlatformCases cover platform applications and endpoints, in a region of
// their own since ListPlatformApplications lists the whole region.
func snsPlatformCases() []*Case {
	return []*Case{{
		Name: "sns/platform/applications",
		Body: func(ctx context.Context, s *Session) {
			platformApplications(ctx, s)
			platformEndpoints(ctx, s)
		},
		Teardown: func(ctx context.Context, s *Session) {
			del := inRegion(regionPlatform, s.side.sns().DeletePlatformApplication)
			for _, pn := range [][2]string{{"GCM", appName}, {"APNS", "app-apns"}, {"GCM", "app-noattrs"}} {
				_, _ = call(ctx, s, "DeletePlatformApplication", &sns.DeletePlatformApplicationInput{
					PlatformApplicationArn: aws.String(platformARN(pn[0], pn[1])),
				}, del)
			}
		},
	}}
}

// platformApplications creates, reads, updates and lists applications.
func platformApplications(ctx context.Context, s *Session) {
	createApp := inRegion(regionPlatform, s.side.sns().CreatePlatformApplication)
	getApp := inRegion(regionPlatform, s.side.sns().GetPlatformApplicationAttributes)
	listApps := inRegion(regionPlatform, s.side.sns().ListPlatformApplications)
	app := func(name, platform string, attrs map[string]string) *sns.CreatePlatformApplicationInput {
		return &sns.CreatePlatformApplicationInput{Name: optional(name), Platform: aws.String(platform), Attributes: attrs}
	}
	keys := func(v string) map[string]string { return map[string]string{attrPrincipal: "p", attrCredential: v} }
	arn := platformARN("GCM", appName)

	_, _ = call(ctx, s, "ListPlatformApplications", &sns.ListPlatformApplicationsInput{}, listApps)
	s.setup(func() string {
		out, _ := call(ctx, s, "CreatePlatformApplication", app(appName, "GCM", keys("key")), createApp)
		if out == nil {
			return ""
		}

		return aws.ToString(out.PlatformApplicationArn)
	})

	for _, in := range []*sns.CreatePlatformApplicationInput{
		app(appName, "GCM", keys("key")),
		app("app-apns", "APNS", keys("c")),
		app("app-credential", "GCM", map[string]string{attrCredential: "c"}),
		app("app-principal", "GCM", map[string]string{attrPrincipal: "p"}),
		app("app-bogus", "BOGUS", keys("c")),
		app("app-noattrs", "GCM", nil),
		app("bad name!", "GCM", keys("c")),
		app("", "GCM", keys("c")),
	} {
		_, _ = call(ctx, s, "CreatePlatformApplication", in, createApp)
	}

	_, _ = call(ctx, s, "GetPlatformApplicationAttributes",
		&sns.GetPlatformApplicationAttributesInput{PlatformApplicationArn: aws.String(arn)}, getApp)
	_, _ = call(ctx, s, "SetPlatformApplicationAttributes", &sns.SetPlatformApplicationAttributesInput{
		PlatformApplicationArn: aws.String(arn),
		Attributes:             map[string]string{"EventEndpointCreated": "arn:aws:sns:x", attrUnknown: "1"},
	}, inRegion(regionPlatform, s.side.sns().SetPlatformApplicationAttributes))
	_, _ = call(ctx, s, "GetPlatformApplicationAttributes",
		&sns.GetPlatformApplicationAttributesInput{PlatformApplicationArn: aws.String(arn + "-missing")}, getApp)
	_, _ = call(ctx, s, "ListPlatformApplications", &sns.ListPlatformApplicationsInput{}, listApps)
}

// optional is nil for an empty name, so a case can leave Name out.
func optional(name string) *string {
	if name == "" {
		return nil
	}

	return aws.String(name)
}

// platformEndpoints creates, reads, updates, publishes to and deletes
// endpoints of the GCM application platformApplications created.
func platformEndpoints(ctx context.Context, s *Session) {
	createEP := inRegion(regionPlatform, s.side.sns().CreatePlatformEndpoint)
	getEP := inRegion(regionPlatform, s.side.sns().GetEndpointAttributes)
	deleteEP := inRegion(regionPlatform, s.side.sns().DeleteEndpoint)
	app := platformARN("GCM", appName)
	endpoint := func(appARN string, token, data *string) *sns.CreatePlatformEndpointInput {
		return &sns.CreatePlatformEndpointInput{
			PlatformApplicationArn: aws.String(appARN), Token: token, CustomUserData: data,
		}
	}

	created := s.setup(func() string {
		ep, _ := call(ctx, s, "CreatePlatformEndpoint",
			endpoint(app, aws.String("device-1"), aws.String("user")), createEP)
		if ep == nil {
			return ""
		}

		return aws.ToString(ep.EndpointArn)
	})

	// No Token and an empty one are two tokens: the second makes an endpoint
	// of its own, and the third finds the first.
	for _, in := range []*sns.CreatePlatformEndpointInput{
		endpoint(app, aws.String("device-1"), nil),
		endpoint(app, aws.String("device-1"), aws.String("other")),
		endpoint(app, nil, nil),
		endpoint(app, aws.String(""), nil),
		endpoint(app, nil, nil),
		endpoint(app+"-missing", aws.String("t"), nil),
	} {
		_, _ = call(ctx, s, "CreatePlatformEndpoint", in, createEP)
	}

	// A side whose create failed while the other's worked goes on with an ARN
	// of no endpoint, so the difference is reported call by call.
	epARN := aws.String(cmp.Or(created,
		"arn:aws:sns:"+regionPlatform+":"+account+":endpoint/GCM/"+appName+"/none"))

	_, _ = call(ctx, s, "GetEndpointAttributes", &sns.GetEndpointAttributesInput{EndpointArn: epARN}, getEP)
	_, _ = call(ctx, s, "SetEndpointAttributes", &sns.SetEndpointAttributesInput{
		EndpointArn: epARN, Attributes: map[string]string{"Enabled": valFalse, "CustomUserData": "u2"},
	}, inRegion(regionPlatform, s.side.sns().SetEndpointAttributes))
	_, _ = call(ctx, s, "GetEndpointAttributes", &sns.GetEndpointAttributesInput{EndpointArn: epARN}, getEP)
	_, _ = call(ctx, s, opPublish, &sns.PublishInput{TargetArn: epARN, Message: aws.String("m")},
		inRegion(regionPlatform, s.side.sns().Publish))
	_, _ = call(ctx, s, "ListEndpointsByPlatformApplication",
		&sns.ListEndpointsByPlatformApplicationInput{PlatformApplicationArn: aws.String(app)},
		inRegion(regionPlatform, s.side.sns().ListEndpointsByPlatformApplication))
	_, _ = call(ctx, s, "DeleteEndpoint", &sns.DeleteEndpointInput{EndpointArn: epARN}, deleteEP)
	_, _ = call(ctx, s, "DeleteEndpoint", &sns.DeleteEndpointInput{EndpointArn: epARN}, deleteEP)
	_, _ = call(ctx, s, "GetEndpointAttributes", &sns.GetEndpointAttributesInput{EndpointArn: epARN}, getEP)
}

// snsSMSCases cover the SMS attributes and the opt-out list, in a region of
// their own since the attributes belong to the region.
func snsSMSCases() []*Case {
	return []*Case{{Name: "sns/sms/attributes", Body: smsAttributes}, {Name: "sns/sms/opt-out", Body: smsOptOut}}
}

func smsAttributes(ctx context.Context, s *Session) {
	get := inRegion(regionSMS, s.side.sns().GetSMSAttributes)
	set := inRegion(regionSMS, s.side.sns().SetSMSAttributes)

	_, _ = call(ctx, s, "GetSMSAttributes", &sns.GetSMSAttributesInput{}, get)
	_, _ = call(ctx, s, "SetSMSAttributes", &sns.SetSMSAttributesInput{
		Attributes: map[string]string{"DefaultSenderID": "gostack", attrSMSType: "Transactional"},
	}, set)
	_, _ = call(ctx, s, "SetSMSAttributes", &sns.SetSMSAttributesInput{
		Attributes: map[string]string{attrSMSType: "Neither"},
	}, set)
	_, _ = call(ctx, s, "SetSMSAttributes", &sns.SetSMSAttributesInput{}, set)
	_, _ = call(ctx, s, "GetSMSAttributes", &sns.GetSMSAttributesInput{}, get)
	_, _ = call(ctx, s, "GetSMSAttributes",
		&sns.GetSMSAttributesInput{Attributes: []string{attrSMSType, attrUnknown}}, get)
}

func smsOptOut(ctx context.Context, s *Session) {
	const number = "+15555550100"

	check := func(n *string) {
		_, _ = call(ctx, s, "CheckIfPhoneNumberIsOptedOut",
			&sns.CheckIfPhoneNumberIsOptedOutInput{PhoneNumber: n}, s.side.sns().CheckIfPhoneNumberIsOptedOut)
	}
	optIn := func(n *string) {
		_, _ = call(ctx, s, "OptInPhoneNumber", &sns.OptInPhoneNumberInput{PhoneNumber: n}, s.side.sns().OptInPhoneNumber)
	}

	check(aws.String(number))
	check(aws.String("not-a-number"))
	check(nil)
	_, _ = call(ctx, s, "ListPhoneNumbersOptedOut", &sns.ListPhoneNumbersOptedOutInput{},
		s.side.sns().ListPhoneNumbersOptedOut)
	optIn(aws.String(number))
	optIn(nil)
	publish(ctx, s, &sns.PublishInput{PhoneNumber: aws.String(number), Message: aws.String("m")})
	publish(ctx, s, &sns.PublishInput{PhoneNumber: aws.String("bad"), Message: aws.String("m")})
}
