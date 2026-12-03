package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
)

// noSecret is a secret name no case creates.
const noSecret = "sm-no-such-secret-0" //nolint:gosec // a secret's name, not a credential

// noSecretARN is a well-formed ARN of a secret no case creates.
//
//nolint:gosec // an ARN, not a credential
const noSecretARN = "arn:aws:secretsmanager:us-east-1:000000000000:secret:sm-no-such-secret-0-AbCdEf"

func smTag(k, v string) types.Tag { return types.Tag{Key: aws.String(k), Value: aws.String(v)} }

func secretCases() []*Case {
	return []*Case{
		createSecretCase(),
		createSecretInvalidCase(),
		describeSecretCase(),
		secretRequiredCase(),
	}
}

// secretRequiredCase leaves out a member each operation's model marks
// required, on a secret that exists, so a server that looks the secret up
// first answers as for a whole request.
func secretRequiredCase() *Case {
	const name = "secretsmanager/secret/required"

	return secretCase(name, 1, func(ctx context.Context, s *Session) {
		id := aws.String(secretName(name, 1))
		sm := s.side.secrets()

		createSecret(ctx, s, &secretsmanager.CreateSecretInput{
			Name: id, SecretString: aws.String("v"), ClientRequestToken: requestToken(name, 1),
		})

		_, _ = call(ctx, s, opCreateSecret, &secretsmanager.CreateSecretInput{
			SecretString: aws.String("v"), ClientRequestToken: requestToken(name, 2),
		}, sm.CreateSecret)
		_, _ = call(ctx, s, opDescribeSecret, &secretsmanager.DescribeSecretInput{}, sm.DescribeSecret)
		_, _ = call(ctx, s, opGetSecretValue, &secretsmanager.GetSecretValueInput{}, sm.GetSecretValue)
		_, _ = call(ctx, s, opPutSecretValue, &secretsmanager.PutSecretValueInput{
			SecretString: aws.String("v"), ClientRequestToken: requestToken(name, 3),
		}, sm.PutSecretValue)
		_, _ = call(ctx, s, "UpdateSecret", &secretsmanager.UpdateSecretInput{
			Description: aws.String("d"), ClientRequestToken: requestToken(name, 4),
		}, sm.UpdateSecret)
		_, _ = call(ctx, s, opDeleteSecret, &secretsmanager.DeleteSecretInput{}, sm.DeleteSecret)
		_, _ = call(ctx, s, "RestoreSecret", &secretsmanager.RestoreSecretInput{}, sm.RestoreSecret)
		_, _ = call(ctx, s, "TagResource", &secretsmanager.TagResourceInput{SecretId: id}, sm.TagResource)
		_, _ = call(ctx, s, "UntagResource", &secretsmanager.UntagResourceInput{SecretId: id}, sm.UntagResource)
		_, _ = call(ctx, s, "ListSecretVersionIds", &secretsmanager.ListSecretVersionIdsInput{}, sm.ListSecretVersionIds)
		_, _ = call(ctx, s, "UpdateSecretVersionStage", &secretsmanager.UpdateSecretVersionStageInput{
			SecretId: id, MoveToVersionId: requestToken(name, 1),
		}, sm.UpdateSecretVersionStage)
		_, _ = call(ctx, s, "GetResourcePolicy", &secretsmanager.GetResourcePolicyInput{}, sm.GetResourcePolicy)
		_, _ = call(ctx, s, "DeleteResourcePolicy", &secretsmanager.DeleteResourcePolicyInput{}, sm.DeleteResourcePolicy)
		_, _ = call(ctx, s, "PutResourcePolicy", &secretsmanager.PutResourcePolicyInput{SecretId: id},
			sm.PutResourcePolicy)
		_, _ = call(ctx, s, "CancelRotateSecret", &secretsmanager.CancelRotateSecretInput{}, sm.CancelRotateSecret)
		_, _ = call(ctx, s, "ReplicateSecretToRegions", &secretsmanager.ReplicateSecretToRegionsInput{SecretId: id},
			sm.ReplicateSecretToRegions)
		_, _ = call(ctx, s, "RemoveRegionsFromReplication", &secretsmanager.RemoveRegionsFromReplicationInput{
			SecretId: id,
		}, sm.RemoveRegionsFromReplication)
		describeSecret(ctx, s, *id)
	})
}

// createSecretCase creates a secret of each kind, and one whose name is taken.
func createSecretCase() *Case {
	const name = "secretsmanager/secret/create"

	return secretCase(name, 4, func(ctx context.Context, s *Session) {
		create := s.side.secrets().CreateSecret

		for i, in := range []*secretsmanager.CreateSecretInput{
			{Name: aws.String(secretName(name, 1)), SecretString: aws.String("v1"), ClientRequestToken: requestToken(name, 1)},
			{
				Name: aws.String(secretName(name, 2)), SecretBinary: []byte{0, 1, 2, 0xff},
				ClientRequestToken: requestToken(name, 2),
			},
			{
				Name: aws.String(secretName(name, 3)), SecretString: aws.String(`{"user":"u","password":"p"}`),
				Description: aws.String("a secret"), Tags: []types.Tag{smTag("b", "2"), smTag("a", "1")},
				ClientRequestToken: requestToken(name, 3),
			},
			{Name: aws.String(secretName(name, 4)), ClientRequestToken: requestToken(name, 4)},
		} {
			_, _ = call(ctx, s, opCreateSecret, in, create)
			describeSecret(ctx, s, secretName(name, i+1))
			readValue(ctx, s, &secretsmanager.GetSecretValueInput{SecretId: aws.String(secretName(name, i+1))})
		}

		// The name is taken: once with the token and value that created it,
		// once with another value.
		_, _ = call(ctx, s, opCreateSecret, &secretsmanager.CreateSecretInput{
			Name: aws.String(secretName(name, 1)), SecretString: aws.String("v1"), ClientRequestToken: requestToken(name, 1),
		}, create)
		_, _ = call(ctx, s, opCreateSecret, &secretsmanager.CreateSecretInput{
			Name: aws.String(secretName(name, 1)), SecretString: aws.String("v2"), ClientRequestToken: requestToken(name, 5),
		}, create)
	})
}

// createSecretInvalidCase sends CreateSecret what it refuses.
func createSecretInvalidCase() *Case {
	const name = "secretsmanager/secret/create-invalid"

	return secretCase(name, 1, func(ctx context.Context, s *Session) {
		n := aws.String(secretName(name, 1))
		token := requestToken(name, 1)

		for _, in := range []*secretsmanager.CreateSecretInput{
			{Name: n, SecretString: aws.String("v"), SecretBinary: []byte("v"), ClientRequestToken: token},
			{Name: aws.String(strings.Repeat("n", 513)), SecretString: aws.String("v"), ClientRequestToken: token},
			{Name: aws.String("bad name!"), SecretString: aws.String("v"), ClientRequestToken: token},
			{Name: aws.String(""), SecretString: aws.String("v"), ClientRequestToken: token},
			{Name: n, SecretString: aws.String("v"), ClientRequestToken: aws.String("short")},
			{Name: n, SecretString: aws.String("v"), ClientRequestToken: aws.String(strings.Repeat("t", 65))},
			{
				Name: n, SecretString: aws.String("v"), Description: aws.String(strings.Repeat("d", 2049)),
				ClientRequestToken: token,
			},
			{Name: n, SecretString: aws.String(strings.Repeat("s", 65537)), ClientRequestToken: token},
			{Name: n, SecretString: aws.String("v"), Tags: []types.Tag{smTag("aws:reserved", "v")}, ClientRequestToken: token},
		} {
			_, _ = call(ctx, s, opCreateSecret, in, s.side.secrets().CreateSecret)
		}
	})
}

// describeSecretCase describes a secret by every form DescribeSecret takes,
// and by ids no secret has.
func describeSecretCase() *Case {
	const name = "secretsmanager/secret/describe"

	return secretCase(name, 1, func(ctx context.Context, s *Session) {
		arn := createSecret(ctx, s, &secretsmanager.CreateSecretInput{
			Name: aws.String(secretName(name, 1)), SecretString: aws.String("v"), ClientRequestToken: requestToken(name, 1),
		})
		partial := arn[:max(0, strings.LastIndex(arn, "-"))]

		for _, id := range []string{secretName(name, 1), arn, partial, noSecret, noSecretARN, ""} {
			describeSecret(ctx, s, id)
		}
	})
}

func secretValueCases() []*Case {
	return []*Case{
		secretStagesCase(),
		secretVersionStageCase(),
		updateSecretCase(),
		randomPasswordCase(),
	}
}

// secretStagesCase puts versions and reads them by stage and by id.
func secretStagesCase() *Case {
	const name = "secretsmanager/value/stages"

	return secretCase(name, 1, func(ctx context.Context, s *Session) {
		id := aws.String(secretName(name, 1))
		t1, t2, t3 := requestToken(name, 1), requestToken(name, 2), requestToken(name, 3)
		put := s.side.secrets().PutSecretValue

		createSecret(ctx, s, &secretsmanager.CreateSecretInput{
			Name: id, SecretString: aws.String("v1"), ClientRequestToken: t1,
		})

		_, _ = call(ctx, s, opPutSecretValue, &secretsmanager.PutSecretValueInput{
			SecretId: id, SecretString: aws.String("v2"), ClientRequestToken: t2,
		}, put)

		for _, in := range []*secretsmanager.GetSecretValueInput{
			{SecretId: id},
			{SecretId: id, VersionStage: aws.String("AWSCURRENT")},
			{SecretId: id, VersionStage: aws.String("AWSPREVIOUS")},
			{SecretId: id, VersionId: t1},
			{SecretId: id, VersionId: t1, VersionStage: aws.String("AWSPREVIOUS")},
			{SecretId: id, VersionId: t1, VersionStage: aws.String("AWSCURRENT")},
			{SecretId: id, VersionId: requestToken(name, 9)},
			{SecretId: id, VersionStage: aws.String("NOSUCHSTAGE")},
			{SecretId: aws.String(noSecret)},
		} {
			readValue(ctx, s, in)
		}

		for _, in := range []*secretsmanager.PutSecretValueInput{
			// The same token and value again is ignored; another value is refused.
			{SecretId: id, SecretString: aws.String("v2"), ClientRequestToken: t2},
			{SecretId: id, SecretString: aws.String("other"), ClientRequestToken: t2},
			// A version with a custom stage leaves AWSCURRENT where it was.
			{SecretId: id, SecretString: aws.String("v3"), ClientRequestToken: t3, VersionStages: []string{"custom"}},
			{SecretId: id, ClientRequestToken: requestToken(name, 4)},
			{SecretId: id, SecretString: aws.String("v"), SecretBinary: []byte("v"), ClientRequestToken: requestToken(name, 5)},
			{SecretId: aws.String(noSecret), SecretString: aws.String("v"), ClientRequestToken: requestToken(name, 6)},
		} {
			_, _ = call(ctx, s, opPutSecretValue, in, put)
		}

		readValue(ctx, s, &secretsmanager.GetSecretValueInput{SecretId: id, VersionStage: aws.String("custom")})
		readValue(ctx, s, &secretsmanager.GetSecretValueInput{SecretId: id})
		listVersions(ctx, s, &secretsmanager.ListSecretVersionIdsInput{SecretId: id})
		describeSecret(ctx, s, *id)
	})
}

func listVersions(ctx context.Context, s *Session, in *secretsmanager.ListSecretVersionIdsInput) {
	_, _ = call(ctx, s, "ListSecretVersionIds", in, s.side.secrets().ListSecretVersionIds)
}

// secretVersionStageCase moves and removes staging labels.
func secretVersionStageCase() *Case {
	const name = "secretsmanager/value/version-stage"

	return secretCase(name, 1, func(ctx context.Context, s *Session) {
		id := aws.String(secretName(name, 1))
		t1, t2, t3 := requestToken(name, 1), requestToken(name, 2), requestToken(name, 3)
		stage := s.side.secrets().UpdateSecretVersionStage

		createSecret(ctx, s, &secretsmanager.CreateSecretInput{
			Name: id, SecretString: aws.String("v1"), ClientRequestToken: t1,
		})

		for _, t := range []*string{t2, t3} {
			_, _ = call(ctx, s, opPutSecretValue, &secretsmanager.PutSecretValueInput{
				SecretId: id, SecretString: t, ClientRequestToken: t,
			}, s.side.secrets().PutSecretValue)
		}

		for _, in := range []*secretsmanager.UpdateSecretVersionStageInput{
			// AWSCURRENT moves back to t1 from t3; AWSPREVIOUS follows to t3.
			{SecretId: id, VersionStage: aws.String("AWSCURRENT"), MoveToVersionId: t1, RemoveFromVersionId: t3},
			// AWSCURRENT is on t1: moving it without naming where it was is refused.
			{SecretId: id, VersionStage: aws.String("AWSCURRENT"), MoveToVersionId: t2},
			{SecretId: id, VersionStage: aws.String("AWSCURRENT"), MoveToVersionId: t2, RemoveFromVersionId: t3},
			{SecretId: id, VersionStage: aws.String("custom"), MoveToVersionId: t2},
			{SecretId: id, VersionStage: aws.String("custom"), MoveToVersionId: t1, RemoveFromVersionId: t2},
			{SecretId: id, VersionStage: aws.String("custom"), RemoveFromVersionId: t1},
			{SecretId: id, VersionStage: aws.String("custom"), MoveToVersionId: requestToken(name, 9)},
			{SecretId: id, VersionStage: aws.String("AWSCURRENT"), RemoveFromVersionId: t1},
			{SecretId: aws.String(noSecret), VersionStage: aws.String("custom"), MoveToVersionId: t1},
		} {
			_, _ = call(ctx, s, "UpdateSecretVersionStage", in, stage)
			listVersions(ctx, s, &secretsmanager.ListSecretVersionIdsInput{SecretId: id})
		}

		listVersions(ctx, s, &secretsmanager.ListSecretVersionIdsInput{SecretId: id, IncludeDeprecated: aws.Bool(true)})
		listVersions(ctx, s, &secretsmanager.ListSecretVersionIdsInput{SecretId: aws.String(noSecret)})
		describeSecret(ctx, s, *id)
	})
}

// updateSecretCase updates a secret's description and value.
func updateSecretCase() *Case {
	const name = "secretsmanager/secret/update"

	return secretCase(name, 1, func(ctx context.Context, s *Session) {
		id := aws.String(secretName(name, 1))
		update := s.side.secrets().UpdateSecret

		createSecret(ctx, s, &secretsmanager.CreateSecretInput{
			Name: id, SecretString: aws.String("v1"), ClientRequestToken: requestToken(name, 1),
		})

		for _, in := range []*secretsmanager.UpdateSecretInput{
			{SecretId: id, Description: aws.String("described"), ClientRequestToken: requestToken(name, 2)},
			{SecretId: id, SecretString: aws.String("v2"), ClientRequestToken: requestToken(name, 3)},
			{SecretId: id, SecretBinary: []byte{9, 8, 7}, ClientRequestToken: requestToken(name, 4)},
			{SecretId: id, SecretString: aws.String("v"), SecretBinary: []byte("v"), ClientRequestToken: requestToken(name, 5)},
			{SecretId: id, Description: aws.String(strings.Repeat("d", 2049)), ClientRequestToken: requestToken(name, 6)},
			{SecretId: aws.String(noSecret), SecretString: aws.String("v"), ClientRequestToken: requestToken(name, 7)},
		} {
			_, _ = call(ctx, s, "UpdateSecret", in, update)
			describeSecret(ctx, s, *id)
		}

		readValue(ctx, s, &secretsmanager.GetSecretValueInput{SecretId: id})
		readValue(ctx, s, &secretsmanager.GetSecretValueInput{SecretId: id, VersionStage: aws.String("AWSPREVIOUS")})
		listVersions(ctx, s, &secretsmanager.ListSecretVersionIdsInput{SecretId: id})
	})
}

// passwordClasses records which kinds of character a password holds.
func passwordClasses(pw, excluded string) map[string]any {
	has := func(f func(rune) bool) bool { return strings.ContainsFunc(pw, f) }

	return map[string]any{
		"lower":    has(func(r rune) bool { return r >= 'a' && r <= 'z' }),
		"upper":    has(func(r rune) bool { return r >= 'A' && r <= 'Z' }),
		"digit":    has(func(r rune) bool { return r >= '0' && r <= '9' }),
		"space":    has(func(r rune) bool { return r == ' ' }),
		"punct":    has(func(r rune) bool { return strings.ContainsRune(passwordPunctuation, r) }),
		"excluded": excluded != "" && strings.ContainsAny(pw, excluded),
	}
}

// passwordPunctuation is the punctuation GetRandomPassword draws from, as its
// API reference lists it.
const passwordPunctuation = "!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~" //nolint:gosec // a character class

// randomPasswordCase asks for passwords of each option and checks on each
// side which kinds of character each holds.
func randomPasswordCase() *Case {
	return &Case{
		Name: "secretsmanager/password",
		Body: func(ctx context.Context, s *Session) {
			for _, in := range []*secretsmanager.GetRandomPasswordInput{
				{},
				{PasswordLength: aws.Int64(1)},
				{PasswordLength: aws.Int64(8), RequireEachIncludedType: aws.Bool(true)},
				{PasswordLength: aws.Int64(4096)},
				{PasswordLength: aws.Int64(64), ExcludeLowercase: aws.Bool(true), ExcludeUppercase: aws.Bool(true)},
				{PasswordLength: aws.Int64(64), ExcludeNumbers: aws.Bool(true), ExcludePunctuation: aws.Bool(true)},
				{PasswordLength: aws.Int64(64), IncludeSpace: aws.Bool(true), RequireEachIncludedType: aws.Bool(true)},
				{PasswordLength: aws.Int64(64), ExcludeCharacters: aws.String("abcdefABCDEF0123!@#")},
				{PasswordLength: aws.Int64(0)},
				{PasswordLength: aws.Int64(4097)},
				{
					ExcludeLowercase: aws.Bool(true), ExcludeUppercase: aws.Bool(true), ExcludeNumbers: aws.Bool(true),
					ExcludePunctuation: aws.Bool(true),
				},
				{ExcludeCharacters: aws.String(strings.Repeat("x", 4097))},
			} {
				out, _ := call(ctx, s, opRandomPassword, in, s.side.secrets().GetRandomPassword)
				if out != nil {
					s.fact("GetRandomPassword holds", passwordClasses(aws.ToString(out.RandomPassword),
						aws.ToString(in.ExcludeCharacters)))
				}
			}
		},
	}
}

func secretAdminCases() []*Case {
	return []*Case{
		deleteSecretCase(),
		secretTagsCase(),
		secretPolicyCase(),
		listSecretsCase(),
		batchGetSecretCase(),
		rotateSecretCase(),
		replicateSecretCase(),
	}
}

// regionReplica is the region the replication case replicates to.
const regionReplica = "eu-west-2"

// replicateSecretCase replicates a secret to another region, writes to the
// replica there, removes it, and replicates again. The replica's value is read
// last: LocalStack crashes on it, and gostack's read marks the primary
// accessed, which a later DescribeSecret would show.
func replicateSecretCase() *Case {
	const name = "secretsmanager/secret/replicate"

	id := aws.String(secretName(name, 1))
	unreplicate := func(ctx context.Context, s *Session) {
		_, _ = call(ctx, s, "RemoveRegionsFromReplication", &secretsmanager.RemoveRegionsFromReplicationInput{
			SecretId: id, RemoveReplicaRegions: []string{regionReplica},
		}, s.side.secrets().RemoveRegionsFromReplication)
	}

	return &Case{
		Name: name,
		Body: func(ctx context.Context, s *Session) {
			createSecret(ctx, s, &secretsmanager.CreateSecretInput{
				Name: id, SecretString: aws.String("v"), ClientRequestToken: requestToken(name, 1),
			})

			replicate := func(secret *string) {
				_, _ = call(ctx, s, "ReplicateSecretToRegions", &secretsmanager.ReplicateSecretToRegionsInput{
					SecretId: secret, AddReplicaRegions: []types.ReplicaRegionType{{Region: aws.String(regionReplica)}},
				}, s.side.secrets().ReplicateSecretToRegions)
			}
			describeReplica := func() {
				_, _ = call(ctx, s, opDescribeSecret, &secretsmanager.DescribeSecretInput{SecretId: id},
					smIn(regionReplica, s.side.secrets().DescribeSecret))
			}

			replicate(id)
			replicate(aws.String(noSecret))
			describeSecret(ctx, s, *id)
			describeReplica()
			_, _ = call(ctx, s, opPutSecretValue, &secretsmanager.PutSecretValueInput{
				SecretId: id, SecretString: aws.String("v2"), ClientRequestToken: requestToken(name, 2),
			}, smIn(regionReplica, s.side.secrets().PutSecretValue))
			_, _ = call(ctx, s, "UpdateSecret", &secretsmanager.UpdateSecretInput{
				SecretId: id, SecretString: aws.String("v3"), ClientRequestToken: requestToken(name, 3),
			}, smIn(regionReplica, s.side.secrets().UpdateSecret))
			_, _ = call(ctx, s, opDeleteSecret, &secretsmanager.DeleteSecretInput{
				SecretId: id, ForceDeleteWithoutRecovery: aws.Bool(true),
			}, smIn(regionReplica, s.side.secrets().DeleteSecret))

			unreplicate(ctx, s)
			describeSecret(ctx, s, *id)
			describeReplica()

			replicate(id)
			_, _ = call(ctx, s, opGetSecretValue, &secretsmanager.GetSecretValueInput{SecretId: id},
				smIn(regionReplica, s.side.secrets().GetSecretValue))
		},
		Teardown: func(ctx context.Context, s *Session) {
			unreplicate(ctx, s)
			forceDelete(ctx, s, *id)
		},
	}
}

// deleteSecretCase schedules a deletion, reads the secret while it waits,
// restores it, and deletes it at once. The DeletionDate is normalized, so a
// fact checks, on each side, that a window of seven days puts it about seven
// days after the call.
func deleteSecretCase() *Case {
	const name = "secretsmanager/secret/delete"

	return secretCase(name, 1, func(ctx context.Context, s *Session) {
		id := aws.String(secretName(name, 1))
		del := s.side.secrets().DeleteSecret
		restore := func(secret string) {
			_, _ = call(ctx, s, "RestoreSecret", &secretsmanager.RestoreSecretInput{SecretId: aws.String(secret)},
				s.side.secrets().RestoreSecret)
		}

		createSecret(ctx, s, &secretsmanager.CreateSecretInput{
			Name: id, SecretString: aws.String("v1"), ClientRequestToken: requestToken(name, 1),
		})

		week := &secretsmanager.DeleteSecretInput{SecretId: id, RecoveryWindowInDays: aws.Int64(recoveryDays)}
		at := time.Now()

		var scheduled *secretsmanager.DeleteSecretOutput

		for _, in := range []*secretsmanager.DeleteSecretInput{
			{SecretId: id, RecoveryWindowInDays: aws.Int64(6)},
			{SecretId: id, RecoveryWindowInDays: aws.Int64(31)},
			{SecretId: id, RecoveryWindowInDays: aws.Int64(7), ForceDeleteWithoutRecovery: aws.Bool(true)},
			{SecretId: aws.String(noSecret)},
			week,
			// Deleting a secret already scheduled for deletion.
			{SecretId: id},
		} {
			out, _ := call(ctx, s, opDeleteSecret, in, del)
			if in == week {
				scheduled = out
			}
		}

		describeSecret(ctx, s, *id)
		readValue(ctx, s, &secretsmanager.GetSecretValueInput{SecretId: id})
		_, _ = call(ctx, s, opPutSecretValue, &secretsmanager.PutSecretValueInput{
			SecretId: id, SecretString: aws.String("v2"), ClientRequestToken: requestToken(name, 2),
		}, s.side.secrets().PutSecretValue)
		_, _ = call(ctx, s, "UpdateSecret", &secretsmanager.UpdateSecretInput{
			SecretId: id, Description: aws.String("d"), ClientRequestToken: requestToken(name, 3),
		}, s.side.secrets().UpdateSecret)
		_, _ = call(ctx, s, opCreateSecret, &secretsmanager.CreateSecretInput{
			Name: id, SecretString: aws.String("v1"), ClientRequestToken: requestToken(name, 4),
		}, s.side.secrets().CreateSecret)

		restore(*id)
		restore(*id)
		restore(noSecret)
		describeSecret(ctx, s, *id)
		readValue(ctx, s, &secretsmanager.GetSecretValueInput{SecretId: id})

		_, _ = call(ctx, s, opDeleteSecret, &secretsmanager.DeleteSecretInput{
			SecretId: id, ForceDeleteWithoutRecovery: aws.Bool(true),
		}, del)
		describeSecret(ctx, s, *id)
		restore(*id)
		s.fact("DeleteSecret RecoveryWindowInDays=7 deletes about 7 days after the call", secretDeletionIn(scheduled, at))
	})
}

// recoveryDays is the shortest recovery window DeleteSecret takes.
const recoveryDays = 7

// secretDeletionIn answers whether a DeleteSecret answer's DeletionDate lies
// recoveryDays after at, give or take a day: "about 7 days", or what it holds.
func secretDeletionIn(out *secretsmanager.DeleteSecretOutput, at time.Time) string {
	if out == nil || out.DeletionDate == nil {
		return "no DeletionDate"
	}

	got := out.DeletionDate.Sub(at)
	want := recoveryDays * day

	if got >= want-day && got <= want+day {
		return fmt.Sprintf("about %d days", recoveryDays)
	}

	return got.Round(time.Hour).String() + " after the call"
}

// secretTagsCase tags and untags a secret.
func secretTagsCase() *Case {
	const name = "secretsmanager/secret/tags"

	return secretCase(name, 1, func(ctx context.Context, s *Session) {
		id := aws.String(secretName(name, 1))
		tag, untag := s.side.secrets().TagResource, s.side.secrets().UntagResource

		createSecret(ctx, s, &secretsmanager.CreateSecretInput{
			Name: id, SecretString: aws.String("v"), Tags: []types.Tag{smTag("a", "1")},
			ClientRequestToken: requestToken(name, 1),
		})

		for _, in := range []*secretsmanager.TagResourceInput{
			{SecretId: id, Tags: []types.Tag{smTag("b", "2"), smTag("c", "")}},
			{SecretId: id, Tags: []types.Tag{smTag("a", "changed")}},
			{SecretId: id, Tags: []types.Tag{smTag("aws:reserved", "v")}},
			{SecretId: id, Tags: []types.Tag{smTag(strings.Repeat("k", 129), "v")}},
			{SecretId: aws.String(noSecret), Tags: []types.Tag{smTag("a", "1")}},
		} {
			_, _ = call(ctx, s, "TagResource", in, tag)
			describeSecret(ctx, s, *id)
		}

		for _, in := range []*secretsmanager.UntagResourceInput{
			{SecretId: id, TagKeys: []string{"b", "missing"}},
			{SecretId: aws.String(noSecret), TagKeys: []string{"a"}},
		} {
			_, _ = call(ctx, s, "UntagResource", in, untag)
			describeSecret(ctx, s, *id)
		}
	})
}

// secretPolicy is a resource policy that grants the account GetSecretValue.
const secretPolicy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow",` +
	`"Principal":{"AWS":"arn:aws:iam::000000000000:root"},"Action":"secretsmanager:GetSecretValue","Resource":"*"}]}`

// secretPolicyCase puts, reads, validates and deletes a resource policy.
func secretPolicyCase() *Case {
	const name = "secretsmanager/secret/policy"

	return secretCase(name, 1, func(ctx context.Context, s *Session) {
		id := aws.String(secretName(name, 1))
		get := func(secret *string) {
			_, _ = call(ctx, s, "GetResourcePolicy", &secretsmanager.GetResourcePolicyInput{SecretId: secret},
				s.side.secrets().GetResourcePolicy)
		}

		createSecret(ctx, s, &secretsmanager.CreateSecretInput{
			Name: id, SecretString: aws.String("v"), ClientRequestToken: requestToken(name, 1),
		})

		get(id)

		for _, in := range []*secretsmanager.PutResourcePolicyInput{
			{SecretId: id, ResourcePolicy: aws.String(secretPolicy)},
			{SecretId: id, ResourcePolicy: aws.String("not json")},
			{SecretId: aws.String(noSecret), ResourcePolicy: aws.String(secretPolicy)},
		} {
			_, _ = call(ctx, s, "PutResourcePolicy", in, s.side.secrets().PutResourcePolicy)
			get(id)
		}

		for _, in := range []*secretsmanager.ValidateResourcePolicyInput{
			{SecretId: id, ResourcePolicy: aws.String(secretPolicy)},
			{ResourcePolicy: aws.String(secretPolicy)},
		} {
			_, _ = call(ctx, s, "ValidateResourcePolicy", in, s.side.secrets().ValidateResourcePolicy)
		}

		for _, secret := range []*string{id, id, aws.String(noSecret)} {
			_, _ = call(ctx, s, "DeleteResourcePolicy", &secretsmanager.DeleteResourcePolicyInput{SecretId: secret},
				s.side.secrets().DeleteResourcePolicy)
		}

		get(id)
		get(aws.String(noSecret))
	})
}

// regionSecretList is the region the list cases run in, alone.
const regionSecretList = "eu-west-1"

// listSecretsCase lists the secrets of a region of its own: whole, by page,
// in each order and by each filter.
func listSecretsCase() *Case {
	const name = "secretsmanager/list/secrets"

	create := func(ctx context.Context, s *Session, in *secretsmanager.CreateSecretInput) {
		s.setup(func() string {
			out, _ := call(ctx, s, opCreateSecret, in, smIn(regionSecretList, s.side.secrets().CreateSecret))
			if out == nil {
				return ""
			}

			return aws.ToString(out.ARN)
		})
	}

	return &Case{
		Name: name,
		Body: func(ctx context.Context, s *Session) {
			create(ctx, s, &secretsmanager.CreateSecretInput{
				Name: aws.String(secretName(name, 1)), SecretString: aws.String("v"),
				Description: aws.String("first"), Tags: []types.Tag{smTag("env", "prod")},
				ClientRequestToken: requestToken(name, 1),
			})
			create(ctx, s, &secretsmanager.CreateSecretInput{
				Name: aws.String(secretName(name, 2)), SecretString: aws.String("v"),
				Description: aws.String("second"), Tags: []types.Tag{smTag("env", "dev"), smTag("team", "a")},
				ClientRequestToken: requestToken(name, 2),
			})
			create(ctx, s, &secretsmanager.CreateSecretInput{
				Name: aws.String(secretName(name, 3)), ClientRequestToken: requestToken(name, 3),
			})
			_, _ = call(ctx, s, opDeleteSecret, &secretsmanager.DeleteSecretInput{SecretId: aws.String(secretName(name, 3))},
				smIn(regionSecretList, s.side.secrets().DeleteSecret))

			list := smIn(regionSecretList, s.side.secrets().ListSecrets)
			filter := func(key types.FilterNameStringType, values ...string) []types.Filter {
				return []types.Filter{{Key: key, Values: values}}
			}

			for _, in := range []*secretsmanager.ListSecretsInput{
				{},
				{IncludePlannedDeletion: aws.Bool(true)},
				{SortOrder: types.SortOrderTypeAsc},
				{SortOrder: types.SortOrderTypeDesc},
				{SortBy: types.SortByTypeName, SortOrder: types.SortOrderTypeDesc},
				{Filters: filter(types.FilterNameStringTypeName, "sm-list-secrets-1")},
				{Filters: filter(types.FilterNameStringTypeName, "sm-list")},
				{Filters: filter(types.FilterNameStringTypeName, "!sm-list-secrets-1")},
				{Filters: filter(types.FilterNameStringTypeDescription, "sec")},
				{Filters: filter(types.FilterNameStringTypeTagKey, "team")},
				{Filters: filter(types.FilterNameStringTypeTagValue, "prod", "dev")},
				{Filters: filter(types.FilterNameStringTypeAll, "first")},
				{Filters: filter("bogus", "x")},
				{MaxResults: aws.Int32(0)},
				{MaxResults: aws.Int32(101)},
			} {
				_, _ = call(ctx, s, "ListSecrets", in, list)
			}

			var token *string

			for range 3 {
				out, _ := call(ctx, s, "ListSecrets", &secretsmanager.ListSecretsInput{
					MaxResults: aws.Int32(1), NextToken: token, SortOrder: types.SortOrderTypeAsc,
				}, list)
				if out == nil || out.NextToken == nil {
					break
				}

				token = out.NextToken
			}
		},
		Teardown: func(ctx context.Context, s *Session) {
			for i := 1; i <= 3; i++ {
				_, _ = call(ctx, s, opDeleteSecret, &secretsmanager.DeleteSecretInput{
					SecretId: aws.String(secretName(name, i)), ForceDeleteWithoutRecovery: aws.Bool(true),
				}, smIn(regionSecretList, s.side.secrets().DeleteSecret))
			}
		},
	}
}

// batchGetSecretCase reads several secrets' values at once.
func batchGetSecretCase() *Case {
	const name = "secretsmanager/value/batch"

	return secretCase(name, 2, func(ctx context.Context, s *Session) {
		for i := 1; i <= 2; i++ {
			createSecret(ctx, s, &secretsmanager.CreateSecretInput{
				Name: aws.String(secretName(name, i)), SecretString: aws.String("v" + secretName(name, i)),
				Tags: []types.Tag{smTag("batch", name)}, ClientRequestToken: requestToken(name, i),
			})
		}

		for _, in := range []*secretsmanager.BatchGetSecretValueInput{
			{SecretIdList: []string{secretName(name, 1), secretName(name, 2)}},
			{SecretIdList: []string{secretName(name, 2), noSecret}},
			{Filters: []types.Filter{{Key: types.FilterNameStringTypeTagValue, Values: []string{name}}}},
			{},
			{SecretIdList: []string{secretName(name, 1)}, Filters: []types.Filter{
				{Key: types.FilterNameStringTypeName, Values: []string{secretName(name, 1)}},
			}},
		} {
			_, _ = call(ctx, s, "BatchGetSecretValue", in, s.side.secrets().BatchGetSecretValue)
		}
	})
}

// rotateSecretCase asks to rotate a secret with no rotation function, and
// cancels a rotation that was never set.
func rotateSecretCase() *Case {
	const name = "secretsmanager/secret/rotate"

	return secretCase(name, 1, func(ctx context.Context, s *Session) {
		id := aws.String(secretName(name, 1))

		createSecret(ctx, s, &secretsmanager.CreateSecretInput{
			Name: id, SecretString: aws.String("v"), ClientRequestToken: requestToken(name, 1),
		})

		for _, in := range []*secretsmanager.RotateSecretInput{
			{SecretId: id, ClientRequestToken: requestToken(name, 2)},
			{SecretId: aws.String(noSecret), ClientRequestToken: requestToken(name, 3)},
		} {
			_, _ = call(ctx, s, "RotateSecret", in, s.side.secrets().RotateSecret)
		}

		for _, secret := range []*string{id, aws.String(noSecret)} {
			_, _ = call(ctx, s, "CancelRotateSecret", &secretsmanager.CancelRotateSecretInput{SecretId: secret},
				s.side.secrets().CancelRotateSecret)
		}

		describeSecret(ctx, s, *id)
	})
}
