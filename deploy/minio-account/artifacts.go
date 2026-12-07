package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	madmin "github.com/minio/madmin-go/v4"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func artifactPolicy(bucket string, write bool) []byte {
	statements := []any{
		map[string]any{"Effect": "Allow", "Action": []string{"s3:GetBucketLocation", "s3:ListBucket"}, "Resource": []string{"arn:aws:s3:::" + bucket}},
		map[string]any{"Effect": "Allow", "Action": []string{"s3:GetObject"}, "Resource": []string{"arn:aws:s3:::" + bucket + "/*"}},
	}
	if write {
		statements = []any{map[string]any{"Effect": "Allow", "Action": []string{"s3:PutObject", "s3:AbortMultipartUpload"}, "Resource": []string{"arn:aws:s3:::" + bucket + "/*"}}}
	}
	b, _ := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": statements})
	return b
}

func runArtifacts(action, path string, data []byte) error {
	var s artifactSettings
	if err := json.Unmarshal(data, &s); err != nil {
		return errors.New("invalid artifact settings")
	}
	if s.Bucket == "" {
		s.Bucket = artifactBucket
	}
	if s.Bucket != artifactBucket || s.Endpoint == "" || s.MainBucket == "" || s.MainBucket == s.Bucket || s.WorkerKey == "" || s.WorkerSecret == "" || s.WorkerPolicy == "" || s.APIKey == "" || s.APISecret == "" || s.APIPolicy == "" {
		return errors.New("artifact settings are incomplete or use an unexpected bucket")
	}
	if !regexp.MustCompile(`^[A-Za-z0-9._-]{1,80}$`).MatchString(s.WorkerPolicy) || !regexp.MustCompile(`^[A-Za-z0-9._-]{1,80}$`).MatchString(s.APIPolicy) || s.WorkerPolicy == s.APIPolicy {
		return errors.New("invalid artifact policy names")
	}
	if s.APIKey == s.AdminKey || s.APIKey == s.WorkerKey || s.WorkerKey == s.AdminKey {
		return errors.New("artifact identities must be distinct from each other and the MinIO administrator")
	}
	if action == "artifact-plan" {
		fmt.Printf("Artifact plan: bucket=%s; worker PutObject/AbortMultipartUpload; API GetObject/GetBucketLocation/ListBucket; no network or state changes\n", s.Bucket)
		return nil
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return errors.New("settings must be a private regular file")
	}
	host, _, err := net.SplitHostPort(s.Endpoint)
	if err != nil || (host != "localhost" && !net.ParseIP(host).IsLoopback()) {
		return errors.New("utility is limited to local MinIO")
	}
	if s.AdminKey == "" || s.AdminSecret == "" {
		return errors.New("administrator credentials are required in private settings")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := madmin.New(s.Endpoint, s.AdminKey, s.AdminSecret, s.TLS)
	if err != nil {
		return failed("artifact administrator client", err)
	}
	client, err := minio.New(s.Endpoint, &minio.Options{Creds: credentials.NewStaticV4(s.AdminKey, s.AdminSecret, ""), Secure: s.TLS})
	if err != nil {
		return errors.New("cannot initialize artifact storage client")
	}
	if action == "artifact-provision" {
		return provisionArtifacts(ctx, admin, client, path, s)
	}
	if action == "artifact-verify" {
		return verifyArtifacts(ctx, admin, client, s)
	}
	return errors.New("unsupported artifact operation")
}

func ensureArtifactPolicy(ctx context.Context, admin *madmin.AdminClient, name string, want []byte) (bool, error) {
	got, err := admin.InfoCannedPolicy(ctx, name)
	if err == nil {
		a, e1 := policyRules(got.Policy)
		b, e2 := policyRules(want)
		if e1 != nil || e2 != nil || a != b {
			return true, operationError{"artifact policy differs from required permissions; preserved", "conflict"}
		}
		return true, nil
	}
	code := madmin.ToErrorResponse(err).Code
	if code == "XMinioAdminNoSuchPolicy" || code == "NoSuchPolicy" {
		return false, nil
	}
	return false, failed("artifact policy lookup", err)
}

func ensureProvisionedPolicy(ctx context.Context, admin *madmin.AdminClient, name string, want []byte) error {
	exists, err := ensureArtifactPolicy(ctx, admin, name, want)
	if err != nil {
		return err
	}
	if !exists {
		return operationError{"required artifact policy is missing; run artifact-provision", "missing_policy"}
	}
	return nil
}

func verifyArtifacts(ctx context.Context, admin *madmin.AdminClient, adminClient *minio.Client, s artifactSettings) error {
	if err := ensureProvisionedPolicy(ctx, admin, s.WorkerPolicy, artifactPolicy(s.Bucket, true)); err != nil {
		return err
	}
	if err := ensureProvisionedPolicy(ctx, admin, s.APIPolicy, artifactPolicy(s.Bucket, false)); err != nil {
		return err
	}
	worker, err := admin.GetUserInfo(ctx, s.WorkerKey)
	if err != nil {
		return failed("worker artifact identity lookup", err)
	}
	if worker.Status != madmin.AccountEnabled || len(worker.MemberOf) != 0 || worker.PolicyName == "" || !hasString(splitPolicies(worker.PolicyName), s.WorkerPolicy) {
		return operationError{"worker identity does not retain a direct policy plus the artifact policy", "unexpected_permissions"}
	}
	api, err := admin.GetUserInfo(ctx, s.APIKey)
	if err != nil {
		return operationError{"dedicated API artifact IAM user is missing or is not a direct user; preserved", "identity_conflict"}
	}
	if api.Status != madmin.AccountEnabled || len(api.MemberOf) != 0 || !sameStrings(splitPolicies(api.PolicyName), []string{s.APIPolicy}) {
		return operationError{"dedicated API artifact identity has unexpected policies or groups; preserved", "unexpected_permissions"}
	}
	exists, err := adminClient.BucketExists(ctx, s.Bucket)
	if err != nil {
		return failed("artifact bucket lookup", err)
	}
	if !exists {
		return operationError{"artifact bucket is missing; run artifact-provision", "missing_bucket"}
	}
	if err := verifyAPIArtifactCredentials(ctx, s); err != nil {
		return err
	}
	if err := verifyWorkerReadCredentials(ctx, s); err != nil {
		return err
	}
	fmt.Printf("Artifact bucket verified: %s; worker write and API read/list policies are present\n", s.Bucket)
	return nil
}

func provisionArtifacts(ctx context.Context, admin *madmin.AdminClient, client *minio.Client, path string, s artifactSettings) error {
	worker, err := admin.GetUserInfo(ctx, s.WorkerKey)
	if err != nil || worker.Status != madmin.AccountEnabled || len(worker.MemberOf) != 0 || worker.PolicyName == "" {
		return operationError{"existing Worker identity must be enabled, ungrouped, and have its read-only policy; preserved", "conflict"}
	}
	api, err := admin.GetUserInfo(ctx, s.APIKey)
	apiExists := err == nil
	if err != nil {
		code := madmin.ToErrorResponse(err).Code
		if code != "XMinioAdminNoSuchUser" && code != "NoSuchUser" {
			return operationError{"dedicated API artifact identity is not an ordinary IAM user; preserved", "identity_conflict"}
		}
	}
	if apiExists {
		if !createdByArtifactBundle(path, s) {
			return operationError{"API artifact IAM user already exists without a matching private creation record; preserved", "conflict"}
		}
		if api.Status != madmin.AccountEnabled || len(api.MemberOf) != 0 || (api.PolicyName != "" && !sameStrings(splitPolicies(api.PolicyName), []string{s.APIPolicy})) {
			return operationError{"API artifact IAM user has unexpected status, groups or policies; preserved", "conflict"}
		}
	}
	for _, item := range []struct {
		name   string
		policy []byte
	}{{s.WorkerPolicy, artifactPolicy(s.Bucket, true)}, {s.APIPolicy, artifactPolicy(s.Bucket, false)}} {
		exists, err := ensureArtifactPolicy(ctx, admin, item.name, item.policy)
		if err != nil {
			return err
		}
		if !exists {
			if err := recordArtifact(path, "policy_create_started", item.name, ""); err != nil {
				return err
			}
			if err := admin.AddCannedPolicy(ctx, item.name, item.policy); err != nil {
				return failed("create artifact policy", err)
			}
			if err := recordArtifact(path, "policy_created", item.name, ""); err != nil {
				return err
			}
		}
	}
	exists, err := client.BucketExists(ctx, s.Bucket)
	if err != nil {
		return failed("artifact bucket lookup", err)
	}
	if !exists {
		if err := recordArtifact(path, "bucket_create_started", "", ""); err != nil {
			return err
		}
		if err := client.MakeBucket(ctx, s.Bucket, minio.MakeBucketOptions{}); err != nil {
			return failed("create artifact bucket", err)
		}
		if err := recordArtifact(path, "bucket_created", "", ""); err != nil {
			return err
		}
		fmt.Printf("Created dedicated artifact bucket %s\n", s.Bucket)
	}
	if !apiExists {
		if err := recordArtifact(path, "api_identity_create_started", "", artifactIdentityDigest(s)); err != nil {
			return err
		}
		if err := admin.AddUser(ctx, s.APIKey, s.APISecret); err != nil {
			return failed("create dedicated API artifact identity", err)
		}
		if err := recordArtifact(path, "api_identity_created", "", artifactIdentityDigest(s)); err != nil {
			return err
		}
	}
	if err := attachPolicy(ctx, admin, s.WorkerKey, s.WorkerPolicy, path); err != nil {
		return err
	}
	if err := attachPolicy(ctx, admin, s.APIKey, s.APIPolicy, path); err != nil {
		return err
	}
	return verifyArtifacts(ctx, admin, client, s)
}

func attachPolicy(ctx context.Context, admin *madmin.AdminClient, user, policy, path string) error {
	info, err := admin.GetUserInfo(ctx, user)
	if err != nil {
		return failed("artifact identity lookup", err)
	}
	policies := splitPolicies(info.PolicyName)
	if hasString(policies, policy) {
		return nil
	}
	if user == "" {
		return errors.New("empty artifact identity")
	}
	if user != "" && len(policies) == 0 && policy == "" {
		return errors.New("empty artifact policy")
	}
	policies = append(policies, policy)
	sort.Strings(policies)
	if err := recordArtifact(path, "policy_attach_started", policy, ""); err != nil {
		return err
	}
	if _, err := admin.AttachPolicy(ctx, madmin.PolicyAssociationReq{User: user, Policies: policies}); err != nil {
		return failed("attach additive artifact policy", err)
	}
	return recordArtifact(path, "policy_attached", policy, "")
}

func verifyAPIArtifactCredentials(ctx context.Context, s artifactSettings) error {
	client, err := minio.New(s.Endpoint, &minio.Options{Creds: credentials.NewStaticV4(s.APIKey, s.APISecret, ""), Secure: s.TLS})
	if err != nil {
		return errors.New("cannot initialize API artifact identity client")
	}
	if _, err := client.GetBucketLocation(ctx, s.Bucket); err != nil {
		return failed("verify API artifact bucket access", err)
	}
	if _, err := client.StatObject(ctx, s.Bucket, "00000000-0000-4000-8000-000000000000", minio.StatObjectOptions{}); err != nil && minio.ToErrorResponse(err).Code != "NoSuchKey" && minio.ToErrorResponse(err).Code != "NoSuchObject" {
		return failed("verify API artifact object read", err)
	}
	listCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	for object := range client.ListObjects(listCtx, s.Bucket, minio.ListObjectsOptions{Prefix: "00000000-0000-4000-8000-000000000000"}) {
		if object.Err != nil {
			return failed("verify API artifact listing", object.Err)
		}
		break
	}
	return nil
}

func verifyWorkerReadCredentials(ctx context.Context, s artifactSettings) error {
	client, err := minio.New(s.Endpoint, &minio.Options{Creds: credentials.NewStaticV4(s.WorkerKey, s.WorkerSecret, ""), Secure: s.TLS})
	if err != nil {
		return errors.New("cannot initialize Worker storage identity client")
	}
	if _, err := client.GetBucketLocation(ctx, s.MainBucket); err != nil {
		return failed("verify Worker main bucket access", err)
	}
	if _, err := client.StatObject(ctx, s.MainBucket, "00000000-0000-4000-8000-000000000000", minio.StatObjectOptions{}); err != nil && minio.ToErrorResponse(err).Code != "NoSuchKey" && minio.ToErrorResponse(err).Code != "NoSuchObject" {
		return failed("verify Worker main bucket object read", err)
	}
	listCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	object, ok := <-client.ListObjects(listCtx, s.MainBucket, minio.ListObjectsOptions{})
	if !ok || minio.ToErrorResponse(object.Err).Code != "AccessDenied" {
		return operationError{"verify Worker main bucket listing remains denied", "unexpected_permissions"}
	}
	return nil
}

func createdByArtifactBundle(path string, s artifactSettings) bool {
	f, err := os.Open(path + ".operations.jsonl")
	if err != nil {
		return false
	}
	defer f.Close()
	digest := artifactIdentityDigest(s)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var entry map[string]string
		if json.Unmarshal(scanner.Bytes(), &entry) == nil && entry["identity_digest"] == digest && (entry["action"] == "api_identity_create_started" || entry["action"] == "api_identity_created") {
			return true
		}
	}
	return false
}

func artifactIdentityDigest(s artifactSettings) string {
	data, _ := json.Marshal([]string{s.Endpoint, s.APIKey, s.APISecret, s.APIPolicy, s.Bucket})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func recordArtifact(path, action, policy, identityDigest string) error {
	f, err := os.OpenFile(path+".operations.jsonl", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	entry := map[string]string{"at": time.Now().UTC().Format(time.RFC3339Nano), "action": action, "policy": policy, "bucket": artifactBucket}
	if identityDigest != "" {
		entry["identity_digest"] = identityDigest
	}
	if err := json.NewEncoder(f).Encode(entry); err != nil {
		return err
	}
	return f.Sync()
}

func splitPolicies(value string) []string {
	out := []string{}
	for _, p := range strings.Split(value, ",") {
		p = strings.TrimSpace(p)
		if p != "" && !hasString(out, p) {
			out = append(out, p)
		}
	}
	return out
}
func hasString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}
func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	sort.Strings(a)
	sort.Strings(b)
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
