// This maintenance utility never downloads or replaces a MinIO server binary.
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

type settings struct {
	Endpoint     string `json:"endpoint"`
	TLS          bool   `json:"tls"`
	Bucket       string `json:"bucket"`
	AdminKey     string `json:"admin_access_key"`
	AdminSecret  string `json:"admin_secret_key"`
	WorkerKey    string `json:"worker_access_key"`
	WorkerSecret string `json:"worker_secret_key"`
	Policy       string `json:"policy"`
}

// artifactSettings are separate from the legacy read-only account settings;
// only explicit artifact-provision performs additive MinIO changes.
type artifactSettings struct {
	Endpoint     string `json:"endpoint"`
	TLS          bool   `json:"tls"`
	Bucket       string `json:"bucket"`
	MainBucket   string `json:"main_bucket"`
	AdminKey     string `json:"admin_access_key"`
	AdminSecret  string `json:"admin_secret_key"`
	WorkerKey    string `json:"worker_access_key"`
	WorkerSecret string `json:"worker_secret_key"`
	WorkerPolicy string `json:"worker_artifact_policy"`
	APIKey       string `json:"api_access_key"`
	APISecret    string `json:"api_secret_key"`
	APIPolicy    string `json:"api_artifact_policy"`
}

const artifactBucket = "hsoj-judge-artifacts"

type operationError struct{ step, code string }

func (e operationError) Error() string { return e.step + " (" + e.code + ")" }

func failed(step string, err error) error {
	code := madmin.ToErrorResponse(err).Code
	if code == "" {
		code = minio.ToErrorResponse(err).Code
	}
	if !regexp.MustCompile(`^[A-Za-z0-9._-]{1,80}$`).MatchString(code) {
		code = "unavailable"
	}
	return operationError{step, code}
}

func record(path, action string, s settings) error {
	f, err := os.OpenFile(path+".operations.jsonl", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := json.NewEncoder(f).Encode(map[string]string{
		"at": time.Now().UTC().Format(time.RFC3339Nano), "action": action,
		"user": s.WorkerKey, "policy": s.Policy, "bucket": s.Bucket,
		"identity": identityDigest(s),
	}); err != nil {
		return err
	}
	return f.Sync()
}

func identityDigest(s settings) string {
	data, _ := json.Marshal([]any{s.Endpoint, s.TLS, s.Bucket, s.WorkerKey, s.WorkerSecret, s.Policy})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func createdByBundle(path string, s settings) bool {
	f, err := os.Open(path + ".operations.jsonl")
	if err != nil {
		return false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var entry map[string]string
		if json.Unmarshal(scanner.Bytes(), &entry) != nil || entry["user"] != s.WorkerKey || entry["policy"] != s.Policy || entry["bucket"] != s.Bucket {
			continue
		}
		// Older bundles recorded successful creation without an identity digest.
		if entry["action"] == "identity_created" && (entry["identity"] == "" || entry["identity"] == identityDigest(s)) {
			return true
		}
		if entry["action"] == "identity_create_started" && entry["identity"] == identityDigest(s) {
			return true
		}
	}
	return false
}

func readPolicy(bucket string) []byte {
	data, _ := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": []any{
		map[string]any{"Effect": "Allow", "Action": []string{"s3:GetBucketLocation"}, "Resource": []string{"arn:aws:s3:::" + bucket}},
		map[string]any{"Effect": "Allow", "Action": []string{"s3:GetObject"}, "Resource": []string{"arn:aws:s3:::" + bucket + "/*"}},
	}})
	return data
}

// Compare permission semantics, tolerating statement order and S3's scalar or
// array representation. Unknown permission fields are a conflict, not an update.
func policyRules(data []byte) (string, error) {
	var policy map[string]json.RawMessage
	if err := json.Unmarshal(data, &policy); err != nil {
		return "", err
	}
	for key := range policy {
		if key != "Version" && key != "Statement" && key != "Id" {
			return "", errors.New("unexpected policy field")
		}
	}
	var version string
	var statements []map[string]json.RawMessage
	if json.Unmarshal(policy["Version"], &version) != nil || version != "2012-10-17" || json.Unmarshal(policy["Statement"], &statements) != nil {
		return "", errors.New("invalid policy")
	}
	rules := make([]string, 0, len(statements))
	for _, statement := range statements {
		for key := range statement {
			if key != "Effect" && key != "Action" && key != "Resource" && key != "Sid" {
				return "", errors.New("unexpected statement field")
			}
		}
		var effect string
		if json.Unmarshal(statement["Effect"], &effect) != nil {
			return "", errors.New("invalid effect")
		}
		rule := []any{effect}
		for _, key := range []string{"Action", "Resource"} {
			var values []string
			if json.Unmarshal(statement[key], &values) != nil {
				var value string
				if json.Unmarshal(statement[key], &value) != nil {
					return "", errors.New("invalid permission")
				}
				values = []string{value}
			}
			sort.Strings(values)
			rule = append(rule, values)
		}
		encoded, _ := json.Marshal(rule)
		rules = append(rules, string(encoded))
	}
	sort.Strings(rules)
	return strings.Join(rules, "\n"), nil
}

func provision(ctx context.Context, path string, s settings) error {
	admin, err := madmin.New(s.Endpoint, s.AdminKey, s.AdminSecret, s.TLS)
	if err != nil {
		return failed("administrator account lookup", err)
	}
	user, err := admin.GetUserInfo(ctx, s.WorkerKey)
	userExists := err == nil
	if err != nil {
		if code := madmin.ToErrorResponse(err).Code; code != "XMinioAdminNoSuchUser" && code != "NoSuchUser" {
			return failed("administrator account lookup", err)
		}
	}
	if userExists {
		if user.Status != madmin.AccountEnabled || len(user.MemberOf) != 0 || (user.PolicyName != "" && user.PolicyName != s.Policy) {
			return operationError{"existing identity has unexpected status, policies or groups; preserved", "conflict"}
		}
		if user.PolicyName == "" && !createdByBundle(path, s) {
			return operationError{"existing identity has no matching creation record; preserved", "conflict"}
		}
	}
	policy := readPolicy(s.Bucket)
	existing, err := admin.InfoCannedPolicy(ctx, s.Policy)
	if err == nil {
		actual, parseErr := policyRules(existing.Policy)
		expected, _ := policyRules(policy)
		if parseErr != nil || actual != expected {
			return operationError{"existing read-only policy differs from this bundle; preserved", "conflict"}
		}
	} else {
		if code := madmin.ToErrorResponse(err).Code; code != "XMinioAdminNoSuchPolicy" && code != "NoSuchPolicy" {
			return failed("read-only policy lookup", err)
		}
		if userExists && !createdByBundle(path, s) {
			return operationError{"existing identity has no matching creation record; preserved", "conflict"}
		}
		if err := record(path, "policy_create_started", s); err != nil {
			return err
		}
		if err := admin.AddCannedPolicy(ctx, s.Policy, policy); err != nil {
			return failed("create read-only policy", err)
		}
		if err := record(path, "policy_created", s); err != nil {
			return err
		}
	}
	if !userExists {
		// Persist intent before the request so a response lost after creation can
		// be resumed with this same bundle, without resetting an existing secret.
		if err := record(path, "identity_create_started", s); err != nil {
			return err
		}
		if err := admin.AddUser(ctx, s.WorkerKey, s.WorkerSecret); err != nil {
			return failed("create dedicated identity", err)
		}
		if err := record(path, "identity_created", s); err != nil {
			return err
		}
	}
	if !userExists || user.PolicyName == "" {
		if err := record(path, "policy_attach_started", s); err != nil {
			return err
		}
		if _, err := admin.AttachPolicy(ctx, madmin.PolicyAssociationReq{User: s.WorkerKey, Policies: []string{s.Policy}}); err != nil {
			return failed("attach read-only policy", err)
		}
		return record(path, "policy_attached", s)
	}
	return nil
}

func main() {
	if len(os.Args) != 3 || (os.Args[1] != "provision" && os.Args[1] != "verify" && os.Args[1] != "artifact-plan" && os.Args[1] != "artifact-verify" && os.Args[1] != "artifact-provision") {
		fmt.Fprintln(os.Stderr, "usage: minio-account provision|verify|artifact-plan|artifact-verify|artifact-provision PRIVATE_SETTINGS_JSON")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2]); err != nil {
		// SDK/HTTP errors can include request details. Keep output independent of secrets.
		fmt.Fprintln(os.Stderr, "MinIO account operation failed; check administrator privileges and local service availability")
		var detail operationError
		if errors.As(err, &detail) {
			fmt.Fprintln(os.Stderr, detail.Error())
		}
		os.Exit(1)
	}
}

func run(action, path string) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return errors.New("settings must be a private regular file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if strings.HasPrefix(action, "artifact-") {
		return runArtifacts(action, path, data)
	}
	var s settings
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	host, _, err := net.SplitHostPort(s.Endpoint)
	if err != nil || (host != "localhost" && !net.ParseIP(host).IsLoopback()) {
		return errors.New("utility is limited to local MinIO")
	}
	if s.Bucket == "" || s.WorkerKey == "" || s.WorkerSecret == "" || s.Policy == "" {
		return errors.New("incomplete configuration")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if action == "provision" {
		if err := provision(ctx, path, s); err != nil {
			return err
		}
	}
	client, err := minio.New(s.Endpoint, &minio.Options{Creds: credentials.NewStaticV4(s.WorkerKey, s.WorkerSecret, ""), Secure: s.TLS})
	if err != nil {
		return err
	}
	if _, err := client.GetBucketLocation(ctx, s.Bucket); err != nil {
		return failed("verify bucket location", err)
	}
	// Read-only probes: a missing object must yield NoSuchKey, and listing is denied.
	if _, err := client.StatObject(ctx, s.Bucket, "00000000-0000-4000-8000-000000000000", minio.StatObjectOptions{}); err != nil && minio.ToErrorResponse(err).Code != "NoSuchKey" {
		return failed("verify object read", err)
	}
	listCtx, listCancel := context.WithCancel(ctx)
	defer listCancel()
	object, ok := <-client.ListObjects(listCtx, s.Bucket, minio.ListObjectsOptions{})
	if !ok || minio.ToErrorResponse(object.Err).Code != "AccessDenied" {
		return operationError{"verify bucket listing is denied", "unexpected_permissions"}
	}
	limited, err := madmin.New(s.Endpoint, s.WorkerKey, s.WorkerSecret, s.TLS)
	if err != nil {
		return err
	}
	// AIStor allows users to inspect their own identity without administrator
	// privileges. Check an unrelated identity to test the administrative boundary.
	if _, err := limited.GetUserInfo(ctx, s.WorkerKey+"-permission-probe"); err == nil || madmin.ToErrorResponse(err).Code != "AccessDenied" {
		return operationError{"verify account administration is denied", "unexpected_permissions"}
	}
	fmt.Println("MinIO worker identity verified: object reads allowed; bucket listing and account administration denied")
	return nil
}
