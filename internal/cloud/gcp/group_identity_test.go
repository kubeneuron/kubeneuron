// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	compute "cloud.google.com/go/compute/apiv1"
	"google.golang.org/api/option"

	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

func TestSavedGroupAndInstanceMustAgree(t *testing.T) {
	for part, field := range []string{"project", "zone"} {
		change := func(id string) string {
			pieces := strings.Split(id, "/")
			pieces[part] = []string{"other-project", "us-central1-b"}[part]
			return strings.Join(pieces, "/")
		}
		t.Run("add-first/"+field, func(t *testing.T) {
			f := newFakeGKE(3)
			p := testProvider(f)
			s := created(t, p)
			s.Instance = change(s.Instance)
			f.calls = nil
			if err := p.ReplaceWithSuccessor(t.Context(), s); !errors.Is(err, cloud.ErrNeedsOperator) || len(f.calls) > 0 {
				t.Fatalf("calls=%v err=%v", f.calls, err)
			}
		})
		t.Run("remove-first/"+field, func(t *testing.T) {
			f := newFakeGKE(3)
			plan := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
			plan.Instance = change(plan.Instance)
			if _, err := testProvider(f).ContinueRemoveFirst(t.Context(), plan); !errors.Is(err, cloud.ErrNeedsOperator) || len(f.calls) > 0 {
				t.Fatalf("calls=%v err=%v", f.calls, err)
			}
		})
	}
}

func TestGroupMemberIdentity(t *testing.T) {
	g := groupRef{project: "ml-project", zone: testZone, name: "group"}
	path := "projects/ml-project/zones/" + testZone + "/instances/node"
	for _, tc := range []struct {
		name, link string
		valid      bool
	}{
		{"node", "", true}, {"", path, true}, {"node", "https://example.invalid/compute/v1/" + path, true},
		{"node", strings.Replace(path, testZone, "us-central1-b", 1), false},
		{"node", strings.Replace(path, "ml-project", "other-project", 1), false},
		{"other", path, false}, {"", "", false},
		{"node", "projects/other/zones/other/instances/other/" + path, false},
		{"node", "https://example.invalid/?location=/" + path, false},
		{"", path + "#fragment", false}, {"node/extra", "", false},
	} {
		if got, err := groupMemberName(g, g.project, tc.name, tc.link); (err == nil) != tc.valid || (tc.valid && got != "node") {
			t.Fatalf("%+v got %q err=%v", tc, got, err)
		}
	}
}

// Use the Compute client for the fresh list while the fake records writes.
type groupMemberAPI struct {
	gkeAPI
	client *sdkAPI
}

func (a groupMemberAPI) Members(ctx context.Context, g groupRef) ([]member, error) {
	return a.client.Members(ctx, g)
}

func TestGroupIdentityFromCompute(t *testing.T) {
	for _, field := range []string{"project", "zone", "name", "member-number", "group-number", "number-conflict",
		"foreign-group", "wrong-zone", "wrong-name", "missing-self-link", "number-match", "id-match"} {
		t.Run(field, func(t *testing.T) {
			ref := newFakeGKE(3).groups[0].ref
			returned := ref
			switch field {
			case "group-number", "number-match", "number-conflict":
				returned.project = "123456789"
			case "foreign-group":
				returned.project = "other-project"
			case "wrong-zone":
				returned.zone = "us-central1-b"
			case "wrong-name":
				returned.name = "another-group"
			}
			link := "https://example.invalid/compute/v1/" + returned.url()
			if field == "missing-self-link" {
				link = ""
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+ref.url()) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"selfLink":%q}`, link)
					return
				}
				if !strings.HasSuffix(r.URL.Path, "/listManagedInstances") {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"managedInstances":[`)
				for i := range 4 {
					if i > 0 {
						_, _ = fmt.Fprint(w, ",")
					}
					name := testName(testZone, i)
					group := groupRef{project: testProject, zone: testZone}
					if field == "member-number" || field == "number-match" || field == "number-conflict" {
						group.project = "123456789"
					}
					listed := name
					if i == 1 {
						switch field {
						case "number-conflict":
							group.project = "987654321"
						case "project":
							group.project = "other-project"
						case "zone":
							group.zone = "us-central1-b"
						case "name":
							listed = "another-machine"
						}
					}
					_, _ = fmt.Fprintf(w, `{"name":%q,"instance":%q,"currentAction":"NONE","instanceStatus":"RUNNING"}`, name, "https://example.invalid/compute/v1/"+group.instancePath(listed))
				}
				_, _ = fmt.Fprint(w, `]}`)
			}))
			defer srv.Close()
			groups, err := compute.NewInstanceGroupManagersRESTClient(t.Context(), option.WithEndpoint(srv.URL), option.WithHTTPClient(srv.Client()))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = groups.Close() }()
			api := &sdkAPI{groups: groups}
			f := newFakeGKE(3)
			p := testProvider(f)
			s := created(t, p)
			f.calls = nil
			p.api = groupMemberAPI{f, api}
			if field == "id-match" || field == "number-match" {
				if err := p.ReplaceWithSuccessor(t.Context(), s); err != nil || len(f.calls) != 1 {
					t.Fatalf("matching paths calls=%v err=%v", f.calls, err)
				}
				return
			}
			if err := p.ReplaceWithSuccessor(t.Context(), s); !errors.Is(err, mutation.ErrGroupIdentity) || len(f.calls) != 0 {
				t.Fatalf("add-first calls=%v err=%v", f.calls, err)
			}
			if err := p.ReleaseSuccessor(t.Context(), s); !errors.Is(err, mutation.ErrGroupIdentity) || len(f.calls) != 0 {
				t.Fatalf("release calls=%v err=%v", f.calls, err)
			}
			f = newFakeGKE(3)
			p = testProvider(f)
			plan := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
			p.api = groupMemberAPI{f, api}
			if _, err := p.ContinueRemoveFirst(t.Context(), plan); !errors.Is(err, mutation.ErrGroupIdentity) || len(f.calls) != 0 {
				t.Fatalf("remove-first calls=%v err=%v", f.calls, err)
			}
		})
	}
}

func TestGroupIdentityRejectsNewName(t *testing.T) {
	f := newFakeGKE(3)
	p := testProvider(f)
	s := created(t, p)
	s.Instance = strings.TrimPrefix(s.ProviderID, "gce://")
	f.calls = nil
	if err := p.ReplaceWithSuccessor(t.Context(), s); !errors.Is(err, mutation.ErrGroupIdentity) || len(f.calls) != 0 {
		t.Fatalf("add-first calls=%v err=%v", f.calls, err)
	}
	f = newFakeGKE(3)
	plan := step(t, f, planRemoveFirst(t, f), cloud.RemoveFirstDeleting)
	f.groups[0].grow(4, nil)
	plan.Instance = testInstance(3)
	if _, err := testProvider(f).ContinueRemoveFirst(t.Context(), plan); !errors.Is(err, mutation.ErrGroupIdentity) || len(f.calls) != 0 {
		t.Fatalf("remove-first calls=%v err=%v", f.calls, err)
	}
}

// A mixed pair must not affect a later replacement on the same client.
func TestMemberProjectIsScopedToOneList(t *testing.T) {
	ref := newFakeGKE(3).groups[0].ref
	numbered := ref
	numbered.project = "123456789"
	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/listManagedInstances") {
			_, _ = fmt.Fprintf(w, `{"managedInstances":[{"instance":%q},{"instance":%q}]}`,
				numbered.instancePath("node-a"), numbered.instancePath("node-b"))
			return
		}
		link := ref.url()
		if reads.Add(1) > 1 {
			link = numbered.url()
		}
		_, _ = fmt.Fprintf(w, `{"selfLink":%q}`, link)
	}))
	defer srv.Close()
	groups, err := compute.NewInstanceGroupManagersRESTClient(t.Context(), option.WithEndpoint(srv.URL), option.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = groups.Close() }()
	api := &sdkAPI{groups: groups}
	if _, err := api.Members(t.Context(), ref); !errors.Is(err, mutation.ErrGroupIdentity) || !errors.Is(err, cloud.ErrNeedsOperator) {
		t.Fatalf("mixed forms: %v", err)
	}
	members, err := api.Members(t.Context(), ref)
	if err != nil || len(members) != 2 || members[0].Name != "node-a" || members[1].Name != "node-b" || reads.Load() != 2 {
		t.Fatalf("second list: %v, err=%v, group reads=%d", members, err, reads.Load())
	}
}

func TestGroupIdentitySelfLink(t *testing.T) {
	base := newFakeGKE(3).groups[0].ref
	withProject := func(project string) groupRef {
		r := base
		r.project = project
		return r
	}
	for _, tc := range []struct {
		name       string
		ask        groupRef
		link       string
		memberProj string
		ok         bool
	}{
		{"matching project IDs", base, "https://example.invalid/compute/v1/" + base.url(), base.project, true},
		{"number asked, id back", withProject("123456"), base.url(), base.project, false},
		{"foreign group and foreign members", base, withProject("other-project").url(), "other-project", false},
		{"other number asked", withProject("123456"), withProject("999999").url(), "999999", false},
		{"query in group link", base, base.url() + "?x=1", base.project, false},
		{"managers spelling differs", base, strings.Replace(base.url(), "instanceGroupManagers", "instanceGroups", 1), base.project, false},
		{"domain project", withProject("example.com:proj"), withProject("example.com:proj").url(), "example.com:proj", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/listManagedInstances") {
					_, _ = fmt.Fprintf(w, `{"managedInstances":[{"instance":%q}]}`, "https://example.invalid/compute/v1/"+withProject(tc.memberProj).instancePath("node-a"))
					return
				}
				_, _ = fmt.Fprintf(w, `{"selfLink":%q}`, tc.link)
			}))
			defer srv.Close()
			g, err := compute.NewInstanceGroupManagersRESTClient(t.Context(), option.WithEndpoint(srv.URL), option.WithHTTPClient(srv.Client()))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = g.Close() }()
			members, err := (&sdkAPI{groups: g}).Members(t.Context(), tc.ask)
			if tc.ok {
				if err != nil || len(members) != 1 || members[0].Name != "node-a" {
					t.Fatalf("members=%v, err=%v", members, err)
				}
				return
			}
			if !errors.Is(err, mutation.ErrGroupIdentity) || !errors.Is(err, cloud.ErrNeedsOperator) || len(members) != 0 {
				t.Fatalf("expected identity refusal, got members=%v, err=%v", members, err)
			}
		})
	}
}
