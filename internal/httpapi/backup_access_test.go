// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// auditedBackupStore is a BackupStore that writes a small snapshot and keeps
// the audit events it is given, or fails to keep them when auditErr is set;
// with snapshotErr set the snapshot fails.
type auditedBackupStore struct {
	mu          sync.Mutex
	snapshots   int
	events      []types.OperationalAuditEvent
	auditErr    error
	snapshotErr error
}

func (a *auditedBackupStore) BackupTo(_ context.Context, path string) error {
	a.mu.Lock()
	a.snapshots++
	a.mu.Unlock()
	if a.snapshotErr != nil {
		return a.snapshotErr
	}
	return writeSnapshot(path, 64)
}

func (a *auditedBackupStore) AppendOperationalAudit(_ context.Context, event *types.OperationalAuditEvent) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.auditErr != nil {
		return a.auditErr
	}
	a.events = append(a.events, *event)
	return nil
}

// subresourceAuth is a Kubernetes-style authenticator that allows the verbs
// on the object in object and those on a subresource in sub, and keeps what
// each request asked for.
type subresourceAuth struct {
	identity OperatorIdentity
	object   map[string]bool
	sub      map[string]bool
	mu       sync.Mutex
	asked    []string
}

func (a *subresourceAuth) AuthenticateOperator(_ *http.Request, verb string) (OperatorIdentity, error) {
	a.mu.Lock()
	a.asked = append(a.asked, verb)
	a.mu.Unlock()
	if !a.object[verb] {
		return OperatorIdentity{}, &statusError{status: http.StatusForbidden}
	}
	return a.identity, nil
}

func (a *subresourceAuth) AuthenticateOperatorSubresource(_ *http.Request, verb, subresource string) (OperatorIdentity, error) {
	a.mu.Lock()
	a.asked = append(a.asked, verb+" "+subresource)
	a.mu.Unlock()
	if !a.sub[verb+" "+subresource] {
		return OperatorIdentity{}, &statusError{status: http.StatusForbidden}
	}
	return a.identity, nil
}

// objectOnlyAuth authenticates like Kubernetes but cannot check a
// subresource.
type objectOnlyAuth struct{ identity OperatorIdentity }

func (a objectOnlyAuth) AuthenticateOperator(*http.Request, string) (OperatorIdentity, error) {
	return a.identity, nil
}

func backupAccessServer(t *testing.T, store *auditedBackupStore) (*Server, http.Handler) {
	t.Helper()
	s, _, _ := basicAuthServer(t)
	s.SetBackupStore(t.Context(), store, t.TempDir())
	return s, s.Routes()
}

func getBackup(handler http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// The shared operator token still downloads the backup, and the download is
// recorded: who, when, how it signed in, nothing about the content.
func TestBackupWithTheOperatorTokenIsAudited(t *testing.T) {
	store := &auditedBackupStore{}
	_, handler := backupAccessServer(t, store)
	rec := getBackup(handler, operatorRequest("GET", "/api/v1/backup", "static-token", ""))
	if rec.Code != http.StatusOK || rec.Body.Len() != 64 {
		t.Fatalf("backup = %d with %d bytes, want 200 with the snapshot", rec.Code, rec.Body.Len())
	}
	if len(store.events) != 1 {
		t.Fatalf("audit events = %d, want 1", len(store.events))
	}
	got := store.events[0]
	if got.Kind != types.ResourceWorkflowStoreBackup || got.Action != "download" || got.Actor != backupTokenActor ||
		got.Params["method"] != "static-token" || len(got.Params) != 1 || got.Time.IsZero() ||
		!strings.HasPrefix(got.ResourceID, "backup-") {
		t.Fatalf("audit event = %+v", got)
	}
	// Each download is a resource of its own, so retention deletes it by age.
	getBackup(handler, operatorRequest("GET", "/api/v1/backup", "static-token", ""))
	if len(store.events) != 2 || store.events[0].ResourceID == store.events[1].ResourceID {
		t.Fatalf("two downloads share a resource: %+v", store.events)
	}
}

// Every panel session is refused, before any snapshot is taken, and is told
// how to download the backup instead. Its ordinary reads keep working.
func TestBackupRefusesEveryPanelSession(t *testing.T) {
	store := &auditedBackupStore{}
	s, handler := backupAccessServer(t, store)
	signIn := login(t, handler, `{"username":"alice","password":"s3cret-pass"}`)
	if signIn.Code != http.StatusOK {
		t.Fatalf("password sign-in = %d", signIn.Code)
	}
	ssoID, err := s.sessions.create(session{actor: "bob@example.com", method: "oidc"}, sessionTTL)
	if err != nil {
		t.Fatal(err)
	}
	cookies := map[string]*http.Cookie{
		"basic": signIn.Result().Cookies()[0],
		"oidc":  {Name: sessionCookie, Value: ssoID},
	}
	for method, cookie := range cookies {
		req := operatorRequest("GET", "/api/v1/backup", "", "")
		req.AddCookie(cookie)
		rec := getBackup(handler, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "kubeneurons/backup") ||
			!strings.Contains(rec.Body.String(), "panel session") {
			t.Fatalf("%s session backup = %d %q, want 403 naming the right", method, rec.Code, rec.Body.String())
		}
		read := operatorRequest("GET", "/api/v1/incidents", "", "")
		read.AddCookie(cookie)
		if rec := getBackup(handler, read); rec.Code != http.StatusOK {
			t.Fatalf("%s session read = %d, want 200", method, rec.Code)
		}
	}
	// A session cookie beside the operator token is still a session.
	req := operatorRequest("GET", "/api/v1/backup", "static-token", "")
	req.AddCookie(cookies["oidc"])
	if rec := getBackup(handler, req); rec.Code != http.StatusForbidden {
		t.Fatalf("session with a bearer token = %d, want 403", rec.Code)
	}
	if store.snapshots != 0 || len(store.events) != 0 {
		t.Fatalf("refused downloads took %d snapshots and %d audit events", store.snapshots, len(store.events))
	}
}

// A Kubernetes identity needs get on the backup subresource; get on the
// object alone, enough for every other read, is refused with the rule to
// grant.
func TestBackupNeedsTheBackupSubresource(t *testing.T) {
	identity := OperatorIdentity{Actor: "system:serviceaccount:ops:backup", Method: "kubernetes"}
	for _, tc := range []struct {
		name string
		sub  map[string]bool
		want int
	}{
		{"reader", nil, http.StatusForbidden},
		{"backup right", map[string]bool{"get backup": true}, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &auditedBackupStore{}
			s, handler := backupAccessServer(t, store)
			auth := &subresourceAuth{identity: identity, object: map[string]bool{"get": true}, sub: tc.sub}
			s.SetOperatorAuthenticator(auth)
			rec := getBackup(handler, operatorRequest("GET", "/api/v1/backup", "k8s-token", ""))
			if rec.Code != tc.want {
				t.Fatalf("backup = %d %q, want %d", rec.Code, rec.Body.String(), tc.want)
			}
			if len(auth.asked) != 1 || auth.asked[0] != "get backup" {
				t.Fatalf("access asked = %v, want only get on the backup subresource", auth.asked)
			}
			if tc.want == http.StatusForbidden {
				if !strings.Contains(rec.Body.String(), `resources: ["kubeneurons/backup"]`) {
					t.Fatalf("refusal does not name the rule: %q", rec.Body.String())
				}
				if store.snapshots != 0 || len(store.events) != 0 {
					t.Fatalf("refused download took a snapshot or an audit event")
				}
				// The same identity still reads everything else.
				if rec := getBackup(handler, operatorRequest("GET", "/api/v1/incidents", "k8s-token", "")); rec.Code != http.StatusOK {
					t.Fatalf("reader's ordinary read = %d", rec.Code)
				}
				return
			}
			if len(store.events) != 1 || store.events[0].Actor != identity.Actor || store.events[0].Params["method"] != "kubernetes" {
				t.Fatalf("audit = %+v, want the reviewed user", store.events)
			}
		})
	}
}

// An authenticator that cannot check a subresource admits nobody to the
// backup, though it admits every other read.
func TestBackupFailsClosedWithoutASubresourceCheck(t *testing.T) {
	store := &auditedBackupStore{}
	s, handler := backupAccessServer(t, store)
	s.SetOperatorAuthenticator(objectOnlyAuth{identity: OperatorIdentity{Actor: "alice", Method: "kubernetes"}})
	if rec := getBackup(handler, operatorRequest("GET", "/api/v1/backup", "k8s-token", "")); rec.Code != http.StatusForbidden {
		t.Fatalf("backup = %d, want 403", rec.Code)
	}
	if rec := getBackup(handler, operatorRequest("GET", "/api/v1/incidents", "k8s-token", "")); rec.Code != http.StatusOK {
		t.Fatalf("read = %d, want 200", rec.Code)
	}
	if store.snapshots != 0 {
		t.Fatal("a snapshot was taken")
	}
}

// No copy leaves the controller unless the audit recorded the download.
func TestBackupIsNotSentWhenTheAuditFails(t *testing.T) {
	store := &auditedBackupStore{auditErr: errors.New("store unavailable")}
	s, handler := backupAccessServer(t, store)
	taken := false
	s.SetBackupTaken(func(context.Context) { taken = true })
	rec := getBackup(handler, operatorRequest("GET", "/api/v1/backup", "static-token", ""))
	if rec.Code != http.StatusInternalServerError || rec.Body.String() != "backup failed: the download could not be recorded in the audit\n" {
		t.Fatalf("backup = %d %q, want 500 saying the audit failed, without the snapshot", rec.Code, rec.Body.String())
	}
	if taken {
		t.Fatal("the store generation was raised for a backup that was not sent")
	}
}

// A snapshot that fails answers 500 with a fixed message: the store's error,
// which can name a path, stays in the controller log, and nothing is audited
// as downloaded.
func TestFailedSnapshotAnswersAFixedMessage(t *testing.T) {
	store := &auditedBackupStore{snapshotErr: errors.New("vacuum into /var/lib/store-path/.backup.db: disk I/O error")}
	s, handler := backupAccessServer(t, store)
	taken := false
	s.SetBackupTaken(func(context.Context) { taken = true })
	rec := getBackup(handler, operatorRequest("GET", "/api/v1/backup", "static-token", ""))
	if rec.Code != http.StatusInternalServerError || rec.Body.String() != "backup failed; the controller log has the error\n" {
		t.Fatalf("backup = %d %q, want 500 with the fixed message", rec.Code, rec.Body.String())
	}
	if store.snapshots != 1 || len(store.events) != 0 || taken {
		t.Fatalf("%d snapshots, audit %+v, taken %v; want one failed snapshot and nothing recorded", store.snapshots, store.events, taken)
	}
}
