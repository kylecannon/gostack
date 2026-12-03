package main

import (
	"context"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

// Regions of their own, for the cases that list what a whole region holds.
const (
	regionParamList  = "eu-central-1"
	regionWindowList = "ap-northeast-1"
)

// ssmTag is a tag.
func ssmTag(k, v string) types.Tag {
	return types.Tag{Key: aws.String(k), Value: aws.String(v)}
}

func ssmParameterCases() []*Case {
	return []*Case{
		putParameterCase(),
		getParameterCase(),
		deleteParameterCase(),
		ssmRequiredCase(),
	}
}

// putParameterCase puts each type of parameter, overwrites one, and puts
// requests each server refuses.
func putParameterCase() *Case {
	const name = "ssm/param/put"

	return paramCase(name, "", 9, func(ctx context.Context, s *Session) {
		p := func(n int) *string { return aws.String(paramName(name, n)) }

		putSetup(ctx, s, &ssm.PutParameterInput{Name: p(1), Value: aws.String("v1"), Type: types.ParameterTypeString})
		readParameter(ctx, s, *p(1), false)

		for _, in := range []*ssm.PutParameterInput{
			{Name: p(1), Value: aws.String("v2"), Type: types.ParameterTypeString},
			{Name: p(1), Value: aws.String("v2"), Type: types.ParameterTypeString, Overwrite: aws.Bool(true)},
			{Name: p(1), Value: aws.String("v3"), Overwrite: aws.Bool(true)},
			{Name: p(1), Value: aws.String("v4"), Type: types.ParameterTypeStringList, Overwrite: aws.Bool(true)},
			{
				Name: p(1), Value: aws.String("v5"), Overwrite: aws.Bool(true),
				Tags: []types.Tag{ssmTag("k", "v")},
			},
			{Name: p(2), Value: aws.String("a,b,c"), Type: types.ParameterTypeStringList},
			{Name: p(3), Value: aws.String("s3"), Type: types.ParameterTypeSecureString},
			{
				Name: p(4), Value: aws.String("s4"), Type: types.ParameterTypeSecureString,
				KeyId: aws.String("alias/aws/ssm"),
			},
			{
				Name: p(5), Value: aws.String("abc"), Type: types.ParameterTypeString,
				Description: aws.String("lower case only"), AllowedPattern: aws.String("^[a-z]+$"),
			},
			{
				Name: p(5), Value: aws.String("ABC"), Type: types.ParameterTypeString, Overwrite: aws.Bool(true),
				AllowedPattern: aws.String("^[a-z]+$"),
			},
			{
				Name: p(6), Value: aws.String(strings.Repeat("a", 5000)), Type: types.ParameterTypeString,
				Tier: types.ParameterTierAdvanced,
			},
			{Name: p(7), Value: aws.String(strings.Repeat("a", 4097)), Type: types.ParameterTypeString},
			{Name: p(7), Value: aws.String("ami-12345678"), Type: types.ParameterTypeString, DataType: aws.String("text")},
			{
				Name: p(8), Value: aws.String("x"), Type: types.ParameterTypeString,
				DataType: aws.String("aws:ec2:image"),
			},
			{
				Name: p(8), Value: aws.String("x"), Type: types.ParameterTypeString,
				DataType: aws.String("bogus"),
			},
			{Name: p(9), Value: aws.String("x")},
			{Name: p(9), Value: aws.String("x"), Type: types.ParameterType("Bogus")},
			{Name: p(9), Value: aws.String("x"), Type: types.ParameterTypeString, Tier: types.ParameterTier("Bogus")},
			{Name: aws.String("/aws/diff/p1"), Value: aws.String("x"), Type: types.ParameterTypeString},
			{Name: aws.String("ssm-diff-p1"), Value: aws.String("x"), Type: types.ParameterTypeString},
			{Name: aws.String(paramPath(name) + "/bad name"), Value: aws.String("x"), Type: types.ParameterTypeString},
		} {
			_, _ = putParameter(ctx, s, in)
		}

		for i := 1; i <= 8; i++ {
			readParameter(ctx, s, paramName(name, i), true)
		}

		readParameter(ctx, s, paramName(name, 3), false)
	})
}

// getParameterCase reads parameters by name, version, ARN and in bulk.
func getParameterCase() *Case {
	const name = "ssm/param/get"

	return paramCase(name, "", 3, func(ctx context.Context, s *Session) {
		p1, p2, p3 := paramName(name, 1), paramName(name, 2), paramName(name, 3)

		putSetup(ctx, s, &ssm.PutParameterInput{Name: &p1, Value: aws.String("one"), Type: types.ParameterTypeString})
		_, _ = putParameter(ctx, s, &ssm.PutParameterInput{
			Name: &p1, Value: aws.String("two"), Type: types.ParameterTypeString, Overwrite: aws.Bool(true),
		})
		_, _ = putParameter(ctx, s, &ssm.PutParameterInput{
			Name: &p2, Value: aws.String("secret"), Type: types.ParameterTypeSecureString,
		})
		_, _ = putParameter(ctx, s, &ssm.PutParameterInput{
			Name: &p3, Value: aws.String("a,b"), Type: types.ParameterTypeStringList,
		})

		for _, n := range []string{
			p1, p1 + ":1", p1 + ":2", p1 + ":3", p1 + ":x",
			"arn:aws:ssm:us-east-1:" + account + ":parameter" + p1,
			strings.TrimPrefix(p1, "/"),
			paramName(name, 4),
		} {
			readParameter(ctx, s, n, false)
		}

		readParameter(ctx, s, p2, false)
		readParameter(ctx, s, p2, true)

		bulk := func(decrypt bool, names ...string) {
			_, _ = call(ctx, s, "GetParameters", &ssm.GetParametersInput{
				Names: names, WithDecryption: aws.Bool(decrypt),
			}, s.side.ssm().GetParameters)
		}

		bulk(false, p1, p2, p3, paramName(name, 4), p1+":1")
		bulk(true, p2, p2)

		many := make([]string, 0, 11)
		for i := 1; i <= 11; i++ {
			many = append(many, paramName(name, i))
		}

		bulk(false, many...)
	})
}

// deleteParameterCase deletes parameters one at a time and in bulk.
func deleteParameterCase() *Case {
	const name = "ssm/param/delete"

	return paramCase(name, "", 3, func(ctx context.Context, s *Session) {
		p1, p2, p3 := paramName(name, 1), paramName(name, 2), paramName(name, 3)

		putSetup(ctx, s, &ssm.PutParameterInput{Name: &p1, Value: aws.String("one"), Type: types.ParameterTypeString})
		_, _ = putParameter(ctx, s, &ssm.PutParameterInput{
			Name: &p2, Value: aws.String("two"), Type: types.ParameterTypeString,
		})

		del := s.side.ssm().DeleteParameter
		_, _ = call(ctx, s, opDeleteParameter, &ssm.DeleteParameterInput{Name: &p1}, del)
		_, _ = call(ctx, s, opDeleteParameter, &ssm.DeleteParameterInput{Name: &p1}, del)

		bulk := s.side.ssm().DeleteParameters
		_, _ = call(ctx, s, "DeleteParameters", &ssm.DeleteParametersInput{Names: []string{p2, p3}}, bulk)

		many := make([]string, 0, 11)
		for i := 1; i <= 11; i++ {
			many = append(many, paramName(name, i))
		}

		_, _ = call(ctx, s, "DeleteParameters", &ssm.DeleteParametersInput{Names: many}, bulk)
		_, _ = call(ctx, s, "DeleteParameters", &ssm.DeleteParametersInput{Names: []string{}}, bulk)
		readParameter(ctx, s, p2, false)
	})
}

// ssmRequiredCase leaves out a member each operation's model marks required.
func ssmRequiredCase() *Case {
	const name = "ssm/param/required"

	return paramCase(name, "", 1, func(ctx context.Context, s *Session) {
		p1 := paramName(name, 1)
		c := s.side.ssm()

		putSetup(ctx, s, &ssm.PutParameterInput{Name: &p1, Value: aws.String("one"), Type: types.ParameterTypeString})

		_, _ = putParameter(ctx, s, &ssm.PutParameterInput{Value: aws.String("v"), Type: types.ParameterTypeString})
		_, _ = putParameter(ctx, s, &ssm.PutParameterInput{
			Name: aws.String(paramName(name, 2)), Type: types.ParameterTypeString,
		})
		_, _ = call(ctx, s, opGetParameter, &ssm.GetParameterInput{}, c.GetParameter)
		_, _ = call(ctx, s, "GetParameters", &ssm.GetParametersInput{}, c.GetParameters)
		_, _ = call(ctx, s, opDeleteParameter, &ssm.DeleteParameterInput{}, c.DeleteParameter)
		_, _ = call(ctx, s, "DeleteParameters", &ssm.DeleteParametersInput{}, c.DeleteParameters)
		_, _ = call(ctx, s, "GetParametersByPath", &ssm.GetParametersByPathInput{}, c.GetParametersByPath)
		_, _ = call(ctx, s, "GetParameterHistory", &ssm.GetParameterHistoryInput{}, c.GetParameterHistory)
		_, _ = call(ctx, s, "LabelParameterVersion", &ssm.LabelParameterVersionInput{Name: &p1},
			c.LabelParameterVersion)
		_, _ = call(ctx, s, "UnlabelParameterVersion", &ssm.UnlabelParameterVersionInput{Name: &p1},
			c.UnlabelParameterVersion)
		_, _ = call(ctx, s, "AddTagsToResource", &ssm.AddTagsToResourceInput{
			ResourceType: types.ResourceTypeForTaggingParameter, ResourceId: &p1,
		}, c.AddTagsToResource)
		_, _ = call(ctx, s, "RemoveTagsFromResource", &ssm.RemoveTagsFromResourceInput{
			ResourceType: types.ResourceTypeForTaggingParameter, ResourceId: &p1,
		}, c.RemoveTagsFromResource)
		_, _ = call(ctx, s, "ListTagsForResource", &ssm.ListTagsForResourceInput{
			ResourceType: types.ResourceTypeForTaggingParameter,
		}, c.ListTagsForResource)
		_, _ = call(ctx, s, "GetMaintenanceWindow", &ssm.GetMaintenanceWindowInput{}, c.GetMaintenanceWindow)
		_, _ = call(ctx, s, "DeleteMaintenanceWindow", &ssm.DeleteMaintenanceWindowInput{}, c.DeleteMaintenanceWindow)
		readParameter(ctx, s, p1, false)
		_, _ = call(ctx, s, "AddTagsToResource", &ssm.AddTagsToResourceInput{
			ResourceId: &p1, Tags: []types.Tag{ssmTag("k", "v")},
		}, c.AddTagsToResource)
		_, _ = call(ctx, s, "AddTagsToResource", &ssm.AddTagsToResourceInput{
			ResourceType: types.ResourceTypeForTaggingParameter, Tags: []types.Tag{ssmTag("k", "v")},
		}, c.AddTagsToResource)
		_, _ = call(ctx, s, "RemoveTagsFromResource", &ssm.RemoveTagsFromResourceInput{
			ResourceType: types.ResourceTypeForTaggingParameter, TagKeys: []string{"k"},
		}, c.RemoveTagsFromResource)
		_, _ = call(ctx, s, "ListTagsForResource", &ssm.ListTagsForResourceInput{ResourceId: &p1},
			c.ListTagsForResource)
	})
}

func ssmVersionCases() []*Case {
	return []*Case{
		historyCase(),
	}
}

// historyCase writes three versions of a parameter, labels them, and reads
// its history and each version by label.
func historyCase() *Case {
	const name = "ssm/version/history"

	return paramCase(name, "", 1, func(ctx context.Context, s *Session) {
		p1 := paramName(name, 1)
		c := s.side.ssm()

		putSetup(ctx, s, &ssm.PutParameterInput{Name: &p1, Value: aws.String("one"), Type: types.ParameterTypeString})
		_, _ = putParameter(ctx, s, &ssm.PutParameterInput{
			Name: &p1, Value: aws.String("two"), Type: types.ParameterTypeString, Overwrite: aws.Bool(true),
		})
		_, _ = putParameter(ctx, s, &ssm.PutParameterInput{
			Name: &p1, Value: aws.String("three"), Overwrite: aws.Bool(true), Description: aws.String("third"),
		})

		history := func(in *ssm.GetParameterHistoryInput) *ssm.GetParameterHistoryOutput {
			out, _ := call(ctx, s, "GetParameterHistory", in, c.GetParameterHistory)

			return out
		}
		label := func(version int64, labels ...string) {
			in := &ssm.LabelParameterVersionInput{Name: &p1, Labels: labels}
			if version != 0 {
				in.ParameterVersion = aws.Int64(version)
			}

			_, _ = call(ctx, s, "LabelParameterVersion", in, c.LabelParameterVersion)
		}

		history(&ssm.GetParameterHistoryInput{Name: &p1})
		label(1, "blue")
		label(0, "green")
		readParameter(ctx, s, p1+":blue", false)
		readParameter(ctx, s, p1+":green", false)
		readParameter(ctx, s, p1+":red", false)
		label(2, "blue")
		history(&ssm.GetParameterHistoryInput{Name: &p1})

		_, _ = call(ctx, s, "UnlabelParameterVersion", &ssm.UnlabelParameterVersionInput{
			Name: &p1, ParameterVersion: aws.Int64(2), Labels: []string{"blue", "nope"},
		}, c.UnlabelParameterVersion)
		_, _ = call(ctx, s, "UnlabelParameterVersion", &ssm.UnlabelParameterVersionInput{
			Name: &p1, ParameterVersion: aws.Int64(9), Labels: []string{"blue"},
		}, c.UnlabelParameterVersion)

		label(3, "1abc", "aws-x", "ssm-x", "has/slash", "ok_label")
		label(9, "late")
		label(1, strings.Repeat("l", 101))

		ten := make([]string, 0, 11)
		for i := range 11 {
			ten = append(ten, "l"+strconv.Itoa(i))
		}

		label(1, ten...)

		_, _ = call(ctx, s, "LabelParameterVersion", &ssm.LabelParameterVersionInput{
			Name: aws.String(paramName(name, 2)), Labels: []string{"x"},
		}, c.LabelParameterVersion)

		history(&ssm.GetParameterHistoryInput{Name: &p1})

		page := history(&ssm.GetParameterHistoryInput{Name: &p1, MaxResults: aws.Int32(2)})
		if page != nil && page.NextToken != nil {
			history(&ssm.GetParameterHistoryInput{Name: &p1, MaxResults: aws.Int32(2), NextToken: page.NextToken})
		}

		history(&ssm.GetParameterHistoryInput{Name: aws.String(paramName(name, 2))})
		history(&ssm.GetParameterHistoryInput{Name: &p1, MaxResults: aws.Int32(51)})
	})
}

func ssmListCases() []*Case {
	return []*Case{
		byPathCase(),
		describeParametersCase(),
	}
}

// byPathCase lists a case's parameters by path, with and without recursion,
// filters and pages.
func byPathCase() *Case {
	const name = "ssm/list/path"

	root := paramPath(name)
	nested := []string{root + "/a/p6", root + "/a/b/p7"}

	c := paramCase(name, "", 5, func(ctx context.Context, s *Session) {
		putSetup(ctx, s, &ssm.PutParameterInput{
			Name: aws.String(paramName(name, 1)), Value: aws.String("one"), Type: types.ParameterTypeString,
		})

		for i, typ := range []types.ParameterType{
			types.ParameterTypeSecureString, types.ParameterTypeStringList, types.ParameterTypeString,
		} {
			_, _ = putParameter(ctx, s, &ssm.PutParameterInput{
				Name: aws.String(paramName(name, i+2)), Value: aws.String("v"), Type: typ,
			})
		}

		for _, n := range nested {
			_, _ = putParameter(ctx, s, &ssm.PutParameterInput{
				Name: aws.String(n), Value: aws.String("nested"), Type: types.ParameterTypeString,
			})
		}

		byPath := func(in *ssm.GetParametersByPathInput) *ssm.GetParametersByPathOutput {
			out, _ := call(ctx, s, "GetParametersByPath", in, s.side.ssm().GetParametersByPath)

			return out
		}

		byPath(&ssm.GetParametersByPathInput{Path: aws.String(root)})
		byPath(&ssm.GetParametersByPathInput{Path: aws.String(root + "/"), Recursive: aws.Bool(true)})
		byPath(&ssm.GetParametersByPathInput{
			Path: aws.String(root), Recursive: aws.Bool(true), WithDecryption: aws.Bool(true),
		})
		byPath(&ssm.GetParametersByPathInput{Path: aws.String(root + "/a")})
		byPath(&ssm.GetParametersByPathInput{
			Path: aws.String(root), Recursive: aws.Bool(true),
			ParameterFilters: []types.ParameterStringFilter{
				{Key: aws.String("Type"), Option: aws.String("Equals"), Values: []string{"String"}},
			},
		})
		byPath(&ssm.GetParametersByPathInput{
			Path: aws.String(root), ParameterFilters: []types.ParameterStringFilter{
				{Key: aws.String("Name"), Values: []string{"p1"}},
			},
		})
		byPath(&ssm.GetParametersByPathInput{
			Path: aws.String(root), ParameterFilters: []types.ParameterStringFilter{
				{Key: aws.String("Path"), Values: []string{root}},
			},
		})

		page := byPath(&ssm.GetParametersByPathInput{
			Path: aws.String(root), Recursive: aws.Bool(true), MaxResults: aws.Int32(3),
		})
		for range 3 {
			if page == nil || page.NextToken == nil {
				break
			}

			page = byPath(&ssm.GetParametersByPathInput{
				Path: aws.String(root), Recursive: aws.Bool(true), MaxResults: aws.Int32(3), NextToken: page.NextToken,
			})
		}

		byPath(&ssm.GetParametersByPathInput{Path: aws.String(strings.TrimPrefix(root, "/"))})
		byPath(&ssm.GetParametersByPathInput{Path: aws.String(root + "/none")})
		byPath(&ssm.GetParametersByPathInput{Path: aws.String(root), MaxResults: aws.Int32(11)})
		byPath(&ssm.GetParametersByPathInput{Path: aws.String("/aws/diff")})
	})

	teardown := c.Teardown
	c.Teardown = func(ctx context.Context, s *Session) {
		teardown(ctx, s)
		_, _ = call(ctx, s, "DeleteParameters", &ssm.DeleteParametersInput{Names: nested},
			s.side.ssm().DeleteParameters)
	}

	return c
}

// describeParametersCase lists the parameters of a region of its own, with
// each kind of filter and in pages.
func describeParametersCase() *Case {
	const name = "ssm/list/describe"

	root := paramPath(name)

	return paramCase(name, regionParamList, 3, func(ctx context.Context, s *Session) {
		put := ssmIn(regionParamList, s.side.ssm().PutParameter)

		s.setup(func() string {
			in := &ssm.PutParameterInput{
				Name: aws.String(paramName(name, 1)), Value: aws.String("one"), Type: types.ParameterTypeString,
				Description: aws.String("first"),
			}

			out, _ := call(ctx, s, opPutParameter, in, put)
			if out == nil {
				return ""
			}

			return paramName(name, 1)
		})

		for i, typ := range []types.ParameterType{types.ParameterTypeSecureString, types.ParameterTypeStringList} {
			_, _ = call(ctx, s, opPutParameter, &ssm.PutParameterInput{
				Name: aws.String(paramName(name, i+2)), Value: aws.String("v"), Type: typ,
			}, put)
		}

		describe := func(in *ssm.DescribeParametersInput) *ssm.DescribeParametersOutput {
			out, _ := call(ctx, s, "DescribeParameters", in, ssmIn(regionParamList, s.side.ssm().DescribeParameters))

			return out
		}
		filter := func(key, option string, values ...string) *ssm.DescribeParametersInput {
			f := types.ParameterStringFilter{Key: aws.String(key), Values: values}
			if option != "" {
				f.Option = aws.String(option)
			}

			return &ssm.DescribeParametersInput{ParameterFilters: []types.ParameterStringFilter{f}}
		}

		describe(&ssm.DescribeParametersInput{})
		describe(filter("Name", "BeginsWith", root+"/p"))
		describe(filter("Name", "Equals", paramName(name, 2)))
		describe(filter("Name", "Contains", "p3"))
		describe(filter("Type", "Equals", "SecureString"))
		describe(filter("KeyId", "Equals", "alias/aws/ssm"))
		describe(filter("Path", "Recursive", "/diff"))
		describe(filter("Path", "OneLevel", root))
		describe(filter("Path", "Contains", root))
		describe(filter("Tier", "Equals", "Standard"))
		describe(filter("DataType", "Equals", "text"))
		describe(filter("Bogus", "Equals", "x"))
		describe(filter("Name", "", root+"/p1"))
		describe(&ssm.DescribeParametersInput{Filters: []types.ParametersFilter{
			{Key: types.ParametersFilterKeyName, Values: []string{paramName(name, 1)}},
		}})
		describe(&ssm.DescribeParametersInput{Filters: []types.ParametersFilter{
			{Key: types.ParametersFilterKeyType, Values: []string{"StringList"}},
		}})

		page := describe(&ssm.DescribeParametersInput{MaxResults: aws.Int32(2)})
		if page != nil && page.NextToken != nil {
			describe(&ssm.DescribeParametersInput{MaxResults: aws.Int32(2), NextToken: page.NextToken})
		}

		describe(&ssm.DescribeParametersInput{MaxResults: aws.Int32(51)})
	})
}

func ssmOtherCases() []*Case {
	return []*Case{
		ssmTagsCase(),
		secretReferenceCase(),
		maintenanceWindowCase(),
	}
}

// ssmTagsCase tags a parameter, lists and removes its tags, and tags what
// does not exist.
func ssmTagsCase() *Case {
	const name = "ssm/tags"

	return paramCase(name, "", 1, func(ctx context.Context, s *Session) {
		p1 := paramName(name, 1)
		c := s.side.ssm()
		param := types.ResourceTypeForTaggingParameter

		putSetup(ctx, s, &ssm.PutParameterInput{
			Name: &p1, Value: aws.String("one"), Type: types.ParameterTypeString, Tags: []types.Tag{ssmTag("k1", "v1")},
		})

		list := func(t types.ResourceTypeForTagging, id string) {
			_, _ = call(ctx, s, "ListTagsForResource", &ssm.ListTagsForResourceInput{
				ResourceType: t, ResourceId: aws.String(id),
			}, c.ListTagsForResource)
		}
		add := func(t types.ResourceTypeForTagging, id string, tags ...types.Tag) {
			_, _ = call(ctx, s, "AddTagsToResource", &ssm.AddTagsToResourceInput{
				ResourceType: t, ResourceId: aws.String(id), Tags: tags,
			}, c.AddTagsToResource)
		}
		remove := func(id string, keys ...string) {
			_, _ = call(ctx, s, "RemoveTagsFromResource", &ssm.RemoveTagsFromResourceInput{
				ResourceType: param, ResourceId: aws.String(id), TagKeys: keys,
			}, c.RemoveTagsFromResource)
		}

		list(param, p1)
		add(param, p1, ssmTag("k2", "v2"), ssmTag("k1", "v1b"))
		list(param, p1)
		remove(p1, "k1", "missing")
		list(param, p1)
		list(param, strings.TrimPrefix(p1, "/"))
		add(param, paramName(name, 2), ssmTag("k", "v"))
		list(param, paramName(name, 2))
		remove(paramName(name, 2), "k")
		add(types.ResourceTypeForTagging("Bogus"), p1, ssmTag("k", "v"))
		list(types.ResourceTypeForTagging("Bogus"), p1)
		add(param, p1, ssmTag("aws:k", "v"))
		add(param, p1, ssmTag(strings.Repeat("k", 129), "v"))
		add(param, p1)
		list(param, p1)

		// Keys added out of key order, and a key the parameter holds added
		// again: the listing's order is compared.
		add(param, p1, ssmTag("b", "1"), ssmTag("a", "1"))
		add(param, p1, ssmTag("k2", "v2b"))
		list(param, p1)
	})
}

// secretReferenceCase reads a Secrets Manager secret through SSM's
// /aws/reference/secretsmanager/ names.
func secretReferenceCase() *Case {
	const (
		name   = "ssm/secret-reference"
		secret = "ssm-secret-reference-1"
		prefix = "/aws/reference/secretsmanager/"
	)

	return &Case{
		Name: name,
		Body: func(ctx context.Context, s *Session) {
			createSecret(ctx, s, &secretsmanager.CreateSecretInput{
				Name: aws.String(secret), SecretString: aws.String(`{"user":"u"}`),
				ClientRequestToken: requestToken(name, 1),
			})

			readParameter(ctx, s, prefix+secret, true)
			readParameter(ctx, s, prefix+secret, false)
			readParameter(ctx, s, prefix+"ssm-no-such-secret", true)
			readParameter(ctx, s, prefix+secret+":AWSCURRENT", true)

			_, _ = call(ctx, s, "GetParameters", &ssm.GetParametersInput{
				Names: []string{prefix + secret}, WithDecryption: aws.Bool(true),
			}, s.side.ssm().GetParameters)
			_, _ = call(ctx, s, "GetParametersByPath", &ssm.GetParametersByPathInput{
				Path: aws.String(strings.TrimSuffix(prefix, "/")), WithDecryption: aws.Bool(true),
			}, s.side.ssm().GetParametersByPath)
			_, _ = putParameter(ctx, s, &ssm.PutParameterInput{
				Name: aws.String(prefix + secret), Value: aws.String("x"), Type: types.ParameterTypeString,
			})
		},
		Teardown: func(ctx context.Context, s *Session) {
			forceDelete(ctx, s, secret)
		},
	}
}

// maintenanceWindowCase creates, reads, lists and deletes a maintenance
// window in a region of its own.
func maintenanceWindowCase() *Case {
	const name = "ssm/window"

	windowName := "diff-" + strings.ReplaceAll(strings.TrimPrefix(name, serviceSSM+"/"), "/", "-")

	return &Case{
		Name: name,
		Body: func(ctx context.Context, s *Session) {
			c := s.side.ssm()
			create := ssmIn(regionWindowList, c.CreateMaintenanceWindow)

			id := s.setup(func() string {
				out, _ := call(ctx, s, opCreateWindow, &ssm.CreateMaintenanceWindowInput{
					Name: aws.String(windowName), Schedule: aws.String("rate(1 day)"), Duration: aws.Int32(2), Cutoff: 1,
					Description: aws.String("d"), ClientToken: requestToken(name, 1),
				}, create)
				if out == nil {
					return ""
				}

				return aws.ToString(out.WindowId)
			})

			for _, in := range []*ssm.CreateMaintenanceWindowInput{
				{Name: aws.String(windowName + "-x"), Schedule: aws.String("rate(1 day)"), Duration: aws.Int32(2), Cutoff: 2},
				{Name: aws.String(windowName + "-x"), Schedule: aws.String("rate(1 day)"), Duration: aws.Int32(25), Cutoff: 1},
				{Name: aws.String("bad name"), Schedule: aws.String("rate(1 day)"), Duration: aws.Int32(2), Cutoff: 1},
			} {
				// The SDK fills a missing ClientToken with a random UUID.
				in.ClientToken = requestToken(name, len(s.calls)+1)
				_, _ = call(ctx, s, opCreateWindow, in, create)
			}

			get := ssmIn(regionWindowList, c.GetMaintenanceWindow)
			_, _ = call(ctx, s, "GetMaintenanceWindow", &ssm.GetMaintenanceWindowInput{WindowId: &id}, get)
			_, _ = call(ctx, s, "GetMaintenanceWindow", &ssm.GetMaintenanceWindowInput{
				WindowId: aws.String("mw-0123456789abcdef0"),
			}, get)
			_, _ = call(ctx, s, "GetMaintenanceWindow", &ssm.GetMaintenanceWindowInput{WindowId: aws.String("bad")}, get)
			_, _ = call(ctx, s, "DescribeMaintenanceWindows", &ssm.DescribeMaintenanceWindowsInput{},
				ssmIn(regionWindowList, c.DescribeMaintenanceWindows))

			del := ssmIn(regionWindowList, c.DeleteMaintenanceWindow)
			_, _ = call(ctx, s, "DeleteMaintenanceWindow", &ssm.DeleteMaintenanceWindowInput{WindowId: &id}, del)
			_, _ = call(ctx, s, "DeleteMaintenanceWindow", &ssm.DeleteMaintenanceWindowInput{WindowId: &id}, del)
			_, _ = call(ctx, s, "GetMaintenanceWindow", &ssm.GetMaintenanceWindowInput{WindowId: &id}, get)
			_, _ = call(ctx, s, "DescribeMaintenanceWindows", &ssm.DescribeMaintenanceWindowsInput{},
				ssmIn(regionWindowList, c.DescribeMaintenanceWindows))
		},
		Teardown: func(ctx context.Context, s *Session) {
			c := s.side.ssm()

			out, _ := call(ctx, s, "DescribeMaintenanceWindows", &ssm.DescribeMaintenanceWindowsInput{},
				ssmIn(regionWindowList, c.DescribeMaintenanceWindows))
			if out == nil {
				return
			}

			for _, w := range out.WindowIdentities {
				if strings.HasPrefix(aws.ToString(w.Name), windowName) {
					_, _ = call(ctx, s, "DeleteMaintenanceWindow", &ssm.DeleteMaintenanceWindowInput{WindowId: w.WindowId},
						ssmIn(regionWindowList, c.DeleteMaintenanceWindow))
				}
			}
		},
	}
}
