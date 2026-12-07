package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	madmin "github.com/minio/madmin-go/v4"
)

func TestArtifactPermissionsAreBucketScopedAndMinimal(t *testing.T) {
	worker, err := policyRules(artifactPolicy(artifactBucket, true))
	if err != nil {
		t.Fatal(err)
	}
	wantWorker, _ := policyRules([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:PutObject","s3:AbortMultipartUpload"],"Resource":"arn:aws:s3:::hsoj-judge-artifacts/*"}]}`))
	if worker != wantWorker {
		t.Fatalf("worker policy has unexpected permissions: %s", worker)
	}
	api, err := policyRules(artifactPolicy(artifactBucket, false))
	if err != nil {
		t.Fatal(err)
	}
	wantAPI, _ := policyRules([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:GetBucketLocation","s3:ListBucket"],"Resource":"arn:aws:s3:::hsoj-judge-artifacts"},{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::hsoj-judge-artifacts/*"}]}`))
	if api != wantAPI {
		t.Fatalf("API policy has unexpected permissions: %s", api)
	}
}

type artifactFixture struct {
	mu                             sync.Mutex
	bucket                         bool
	policies                       map[string][]byte
	users                          map[string]string
	creates, attaches, userCreates int
}

func (f *artifactFixture) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	admin := strings.Contains(r.Header.Get("Authorization"), "fixture-admin/")
	if admin && strings.Contains(r.URL.Path, "/minio/admin/") {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/user-info"):
			key := r.URL.Query().Get("accessKey")
			policy, ok := f.users[key]
			if !ok {
				w.WriteHeader(404)
				fmt.Fprint(w, `{"Code":"XMinioAdminNoSuchUser"}`)
				return
			}
			json.NewEncoder(w).Encode(madmin.UserInfo{Status: madmin.AccountEnabled, PolicyName: policy})
		case strings.HasSuffix(r.URL.Path, "/add-user"):
			body, _ := madmin.DecryptData("admin-secret", r.Body)
			var request madmin.AddOrUpdateUserReq
			if json.Unmarshal(body, &request) != nil || request.SecretKey == "" {
				w.WriteHeader(400)
				return
			}
			f.users[r.URL.Query().Get("accessKey")] = ""
			f.userCreates++
			w.WriteHeader(200)
		case strings.HasSuffix(r.URL.Path, "/info-canned-policy"):
			name := r.URL.Query().Get("name")
			policy, ok := f.policies[name]
			if !ok {
				w.WriteHeader(404)
				fmt.Fprint(w, `{"Code":"XMinioAdminNoSuchPolicy"}`)
				return
			}
			json.NewEncoder(w).Encode(madmin.PolicyInfo{PolicyName: name, Policy: policy})
		case strings.HasSuffix(r.URL.Path, "/add-canned-policy"):
			name := r.URL.Query().Get("name")
			body, _ := io.ReadAll(r.Body)
			if name == "" || len(body) == 0 {
				w.WriteHeader(400)
				return
			}
			f.policies[name] = body
			f.creates++
			w.WriteHeader(200)
		case strings.HasSuffix(r.URL.Path, "/idp/builtin/policy/attach"):
			_, _ = io.Copy(io.Discard, r.Body) // madmin encodes the request as msgpack.
			if f.attaches == 0 {
				f.users["fixture-worker"] = "worker-readonly,worker-artifact-write"
			} else {
				f.users["fixture-api"] = "api-artifact-read"
			}
			f.attaches++
			w.WriteHeader(204)
		default:
			w.WriteHeader(400)
		}
		return
	}
	if r.URL.Query().Has("location") {
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprint(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`)
		return
	}
	if r.Method == http.MethodHead && strings.TrimSuffix(r.URL.Path, "/") == "/"+artifactBucket {
		if f.bucket {
			w.WriteHeader(200)
		} else {
			w.WriteHeader(404)
			fmt.Fprint(w, `<Error><Code>NoSuchBucket</Code></Error>`)
		}
		return
	}
	if r.Method == http.MethodPut && strings.TrimSuffix(r.URL.Path, "/") == "/"+artifactBucket {
		f.bucket = true
		w.WriteHeader(200)
		return
	}
	if r.Method == http.MethodHead && strings.Contains(r.URL.Path, "/") {
		w.Header().Set("x-amz-error-code", "NoSuchKey")
		w.WriteHeader(404)
		return
	}
	if r.Method == http.MethodGet && r.URL.Query().Has("list-type") {
		if strings.Contains(r.Header.Get("Authorization"), "fixture-api/") {
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprint(w, `<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></ListBucketResult>`)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(403)
		fmt.Fprint(w, `<Error><Code>AccessDenied</Code></Error>`)
		return
	}
	w.WriteHeader(403)
}

func TestArtifactProvisionIsScopedAndIdempotentAgainstFakeMinIO(t *testing.T) {
	f := &artifactFixture{policies: map[string][]byte{}, users: map[string]string{"fixture-worker": "worker-readonly"}}
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	defer server.Close()
	s := artifactSettings{Endpoint: strings.TrimPrefix(server.URL, "http://"), Bucket: artifactBucket, MainBucket: "hsoj-files", AdminKey: "fixture-admin", AdminSecret: "admin-secret", WorkerKey: "fixture-worker", WorkerSecret: "worker-secret", WorkerPolicy: "worker-artifact-write", APIKey: "fixture-api", APISecret: "api-secret", APIPolicy: "api-artifact-read"}
	data, _ := json.Marshal(s)
	path := filepath.Join(t.TempDir(), "artifact.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run("artifact-provision", path); err != nil {
		t.Fatal(err)
	}
	if err := run("artifact-provision", path); err != nil {
		t.Fatal(err)
	}
	if err := run("artifact-verify", path); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	bucket, creates, attaches, userCreates := f.bucket, f.creates, f.attaches, f.userCreates
	workerPolicy, apiPolicy := append([]byte(nil), f.policies[s.WorkerPolicy]...), append([]byte(nil), f.policies[s.APIPolicy]...)
	workerAssignment, apiAssignment := f.users[s.WorkerKey], f.users[s.APIKey]
	beforePolicies, beforeAttaches, beforeUsers := f.creates, f.attaches, f.userCreates
	f.mu.Unlock()
	if !bucket || creates != 2 || attaches != 2 || userCreates != 1 {
		t.Fatalf("provision not idempotent: bucket=%v policy creates=%d attachments=%d user creates=%d", bucket, creates, attaches, userCreates)
	}
	workerRules, err := policyRules(workerPolicy)
	if err != nil || workerRules != mustPolicyRules(t, artifactPolicy(artifactBucket, true)) {
		t.Fatal("worker policy differs from exact required policy")
	}
	apiRules, err := policyRules(apiPolicy)
	if err != nil || apiRules != mustPolicyRules(t, artifactPolicy(artifactBucket, false)) {
		t.Fatal("API policy differs from exact required policy")
	}
	if strings.Contains(workerAssignment, s.APIPolicy) || strings.Contains(apiAssignment, s.WorkerPolicy) {
		t.Fatal("cross-attached artifact policies")
	}
	s.APISecret = "different-secret"
	data, _ = json.Marshal(s)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run("artifact-provision", path); err == nil {
		t.Fatal("existing API identity accepted a different secret")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.creates != beforePolicies || f.attaches != beforeAttaches || f.userCreates != beforeUsers {
		t.Fatal("mismatched API secret changed existing policy or identity")
	}
}

func TestArtifactProvisionPreservesUnknownExistingAPIIdentity(t *testing.T) {
	f := &artifactFixture{policies: map[string][]byte{}, users: map[string]string{"fixture-worker": "worker-readonly", "fixture-api": "unrelated-policy"}}
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	defer server.Close()
	s := artifactSettings{Endpoint: strings.TrimPrefix(server.URL, "http://"), Bucket: artifactBucket, MainBucket: "hsoj-files", AdminKey: "fixture-admin", AdminSecret: "admin-secret", WorkerKey: "fixture-worker", WorkerSecret: "worker-secret", WorkerPolicy: "worker-artifact-write", APIKey: "fixture-api", APISecret: "api-secret", APIPolicy: "api-artifact-read"}
	data, _ := json.Marshal(s)
	path := filepath.Join(t.TempDir(), "artifact.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run("artifact-provision", path); err == nil {
		t.Fatal("unknown API identity was accepted")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.bucket || f.creates != 0 || f.attaches != 0 || f.userCreates != 0 || f.users[s.APIKey] != "unrelated-policy" {
		t.Fatal("unknown API identity changed existing MinIO state")
	}
}

func mustPolicyRules(t *testing.T, data []byte) string {
	t.Helper()
	rules, err := policyRules(data)
	if err != nil {
		t.Fatal(err)
	}
	return rules
}

func TestArtifactPlanIsOfflineAndRejectsWrongBucket(t *testing.T) {
	s := artifactSettings{Endpoint: "127.0.0.1:9000", Bucket: artifactBucket, MainBucket: "hsoj-files", WorkerKey: "w", WorkerSecret: "ws", WorkerPolicy: "wp", APIKey: "a", APISecret: "as", APIPolicy: "ap"}
	data, _ := json.Marshal(s)
	path := filepath.Join(t.TempDir(), "artifact.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run("artifact-plan", path); err != nil {
		t.Fatal(err)
	}
	s.Bucket = "hsoj-files"
	data, _ = json.Marshal(s)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run("artifact-plan", path); err == nil {
		t.Fatal("accepted main data bucket as artifact bucket")
	}
}
