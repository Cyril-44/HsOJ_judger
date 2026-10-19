package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	madmin "github.com/minio/madmin-go/v4"
)

func TestVerificationOnlyUsesLocalReadRequests(t *testing.T) {
	var location, stat, listing, admin atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			t.Error("verification changed storage")
			w.WriteHeader(500)
			return
		}
		if !strings.Contains(r.Header.Get("Authorization"), "fixture-worker") {
			t.Error("verification used administrator credentials")
		}
		switch {
		case r.URL.Query().Has("location"):
			location.Store(true)
			w.Header().Set("Content-Type", "application/xml")
			w.Write([]byte(`<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`))
		case r.Method == http.MethodHead:
			stat.Store(true)
			w.WriteHeader(http.StatusNotFound)
		case strings.HasPrefix(r.URL.Path, "/minio/admin/"):
			admin.Store(true)
			if r.URL.Query().Get("accessKey") == "fixture-worker" {
				json.NewEncoder(w).Encode(madmin.UserInfo{Status: madmin.AccountEnabled})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"Code":"AccessDenied","Message":"Access Denied"}`))
		default:
			listing.Store(true)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`))
		}
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "settings.json")
	data, _ := json.Marshal(settings{Endpoint: strings.TrimPrefix(server.URL, "http://"), Bucket: "fixture", AdminKey: "unused-admin", AdminSecret: "unused-admin-secret", WorkerKey: "fixture-worker", WorkerSecret: "fixture-worker-secret", Policy: "fixture-policy"})
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run("verify", path); err != nil {
		t.Fatal(err)
	}
	if !location.Load() || !stat.Load() || !listing.Load() || !admin.Load() {
		t.Fatal("permission verification incomplete")
	}
}

type provisionFixture struct {
	mu                                 sync.Mutex
	user, policy, attached, failAttach bool
	foreignPolicy, foreignUser         bool
	creates, policies, attaches        int
}

func (f *provisionFixture) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	admin := strings.Contains(r.Header.Get("Authorization"), "fixture-admin/")
	errorResponse := func(code string, status int) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"Code":%q,"Message":"fixture"}`, code)
	}
	if admin {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/user-info"):
			if !f.user {
				errorResponse("XMinioAdminNoSuchUser", http.StatusNotFound)
				return
			}
			policy := ""
			if f.attached {
				policy = "fixture-policy"
			}
			if f.foreignUser {
				policy = "unrelated-policy"
			}
			json.NewEncoder(w).Encode(madmin.UserInfo{PolicyName: policy, Status: madmin.AccountEnabled})
		case strings.HasSuffix(r.URL.Path, "/info-canned-policy"):
			if !f.policy {
				errorResponse("XMinioAdminNoSuchPolicy", http.StatusNotFound)
				return
			}
			policy := readPolicy("fixture")
			if f.foreignPolicy {
				policy = readPolicy("unrelated-bucket")
			}
			json.NewEncoder(w).Encode(madmin.PolicyInfo{PolicyName: "fixture-policy", Policy: policy})
		case strings.HasSuffix(r.URL.Path, "/add-canned-policy") && r.Method == http.MethodPut:
			f.policy = true
			f.policies++
		case strings.HasSuffix(r.URL.Path, "/add-user") && r.Method == http.MethodPut:
			f.user = true
			f.creates++
		case strings.HasSuffix(r.URL.Path, "/idp/builtin/policy/attach") && r.Method == http.MethodPost:
			f.attaches++
			if f.failAttach {
				f.failAttach = false
				errorResponse("AccessDenied", http.StatusForbidden)
				return
			}
			f.attached = true
			w.WriteHeader(http.StatusNoContent)
		default:
			errorResponse("UnexpectedRequest", http.StatusBadRequest)
		}
		return
	}
	// Read-only verification with the worker credentials.
	switch {
	case r.URL.Query().Has("location") && f.attached:
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprint(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`)
	case r.Method == http.MethodHead && f.attached:
		w.WriteHeader(http.StatusNotFound)
	case strings.Contains(r.URL.Path, "/minio/admin/"):
		if r.URL.Query().Get("accessKey") == "fixture-worker" {
			json.NewEncoder(w).Encode(madmin.UserInfo{Status: madmin.AccountEnabled})
			return
		}
		errorResponse("AccessDenied", http.StatusForbidden)
	default:
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<Error><Code>AccessDenied</Code></Error>`)
	}
}

func provisionSettings(t *testing.T, f *provisionFixture) (string, settings) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	s := settings{Endpoint: strings.TrimPrefix(server.URL, "http://"), Bucket: "fixture", AdminKey: "fixture-admin", AdminSecret: "fixture-admin-secret", WorkerKey: "fixture-worker", WorkerSecret: "fixture-worker-secret", Policy: "fixture-policy"}
	data, _ := json.Marshal(s)
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path, s
}

func TestProvisionResumesAfterIdentityCreationWithoutResettingSecret(t *testing.T) {
	f := &provisionFixture{failAttach: true}
	path, s := provisionSettings(t, f)
	if err := run("provision", path); err == nil {
		t.Fatal("fixture did not interrupt policy attachment")
	}
	if err := run("provision", path); err != nil {
		t.Fatal(err)
	}
	if err := run("provision", path); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.creates != 1 || f.policies != 1 || f.attaches != 2 {
		t.Fatalf("repeated run replaced existing state: users=%d policies=%d attachments=%d", f.creates, f.policies, f.attaches)
	}
	log, err := os.ReadFile(path + ".operations.jsonl")
	if err != nil || strings.Contains(string(log), s.WorkerSecret) || strings.Contains(string(log), s.AdminSecret) {
		t.Fatal("operation history is missing or contains a secret")
	}
}

func TestProvisionResumesLostCreationResponseAndOldBundleJournal(t *testing.T) {
	for _, old := range []bool{false, true} {
		t.Run(fmt.Sprintf("old_journal=%t", old), func(t *testing.T) {
			f := &provisionFixture{user: true, policy: true}
			path, s := provisionSettings(t, f)
			if old {
				data, _ := json.Marshal(map[string]string{"action": "identity_created", "user": s.WorkerKey, "policy": s.Policy, "bucket": s.Bucket})
				if err := os.WriteFile(path+".operations.jsonl", append(data, '\n'), 0600); err != nil {
					t.Fatal(err)
				}
			} else if err := record(path, "identity_create_started", s); err != nil {
				t.Fatal(err)
			}
			if err := run("provision", path); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.creates != 0 || f.policies != 0 || f.attaches != 1 {
				t.Fatal("resuming an existing identity recreated its credentials or policy")
			}
		})
	}
}

func TestProvisionResumesAfterPolicyCreationAndAcceptsCompletedIdentity(t *testing.T) {
	for _, complete := range []bool{false, true} {
		t.Run(fmt.Sprintf("complete=%t", complete), func(t *testing.T) {
			f := &provisionFixture{user: complete, policy: true, attached: complete}
			path, _ := provisionSettings(t, f)
			if err := run("provision", path); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.policies != 0 || (complete && (f.creates != 0 || f.attaches != 0)) || (!complete && (f.creates != 1 || f.attaches != 1)) {
				t.Fatal("completed steps were repeated")
			}
		})
	}
}

func TestProvisionRejectsCreationIntentForDifferentCredentials(t *testing.T) {
	f := &provisionFixture{user: true, policy: true}
	path, s := provisionSettings(t, f)
	s.WorkerSecret = "another-identity-secret"
	if err := record(path, "identity_create_started", s); err != nil {
		t.Fatal(err)
	}
	if err := run("provision", path); err == nil {
		t.Fatal("creation record for different credentials accepted")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.creates != 0 || f.policies != 0 || f.attaches != 0 {
		t.Fatal("mismatched history changed an existing identity")
	}
}

func TestProvisionPreservesConflictingExistingState(t *testing.T) {
	for name, f := range map[string]*provisionFixture{
		"unknown identity":  {user: true, policy: true},
		"other permissions": {user: true, policy: true, foreignUser: true},
		"different policy":  {policy: true, foreignPolicy: true},
	} {
		t.Run(name, func(t *testing.T) {
			path, _ := provisionSettings(t, f)
			if err := run("provision", path); err == nil {
				t.Fatal("conflicting state accepted")
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.creates != 0 || f.policies != 0 || f.attaches != 0 {
				t.Fatal("conflict changed an existing account or policy")
			}
		})
	}
}

func TestPolicyComparisonAcceptsS3FormattingButRejectsExtraPermissions(t *testing.T) {
	expected, err := policyRules(readPolicy("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	formatted := `{"Version":"2012-10-17","Statement":[{"Sid":"objects","Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::fixture/*"},{"Effect":"Allow","Action":"s3:GetBucketLocation","Resource":"arn:aws:s3:::fixture"}]}`
	actual, err := policyRules([]byte(formatted))
	if err != nil || actual != expected {
		t.Fatal("equivalent S3 policy rejected")
	}
	broader := strings.ReplaceAll(formatted, "s3:GetObject", "s3:*")
	actual, err = policyRules([]byte(broader))
	if err == nil && actual == expected {
		t.Fatal("additional permissions accepted")
	}
}

func TestProvisioningStopsAtDeniedAdministratorLookup(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet {
			t.Error("account provisioning continued after a permission denial")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"Code":"AccessDenied","Message":"user does not exist"}`))
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "settings.json")
	data, _ := json.Marshal(settings{Endpoint: strings.TrimPrefix(server.URL, "http://"), Bucket: "fixture", AdminKey: "fixture-admin", AdminSecret: "fixture-admin-secret", WorkerKey: "fixture-worker", WorkerSecret: "fixture-worker-secret", Policy: "fixture-policy"})
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run("provision", path); err == nil {
		t.Fatal("permission denial ignored")
	}
	if requests.Load() != 1 {
		t.Fatal("permission denial did not stop further administrative requests")
	}
}
