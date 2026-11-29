// SPDX-License-Identifier: Apache-2.0

package decision

import (
	"reflect"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A profile's config digest is the one it had when the profile's JSON keys
// were its Go field names: autonomy plans and approvals made before the keys
// changed stay bound to the same digest. The values were computed by the
// release before the change.
func TestConfigDigestIsUnchanged(t *testing.T) {
	profile := &config.AcceleratorRuntimeProfile{
		Name: "nvidia-a100", NodeSelector: map[string]string{"pool": "a100", "zone": "b"},
		Vendor: types.AcceleratorVendorNVIDIA, ProfileDigest: "sha256:profile", DriverVersion: "550.54.15",
		RuntimeVersion: "dcgm-3.3.5", ProfileUID: "profile-uid", ProfileGeneration: 7,
		MaxReportAge: config.Duration(5 * time.Minute),
		AllowedActions: []config.AcceleratorActionPolicy{
			{Action: types.AcceleratorActionResetDevice, Scopes: []types.AcceleratorTargetScope{types.AcceleratorScopePhysicalDevice}, RequireVerifiedUnpartitionedTopology: true},
			{Action: types.AcceleratorActionCollectDiagnostics},
		},
	}
	for _, tc := range []struct {
		profile *config.AcceleratorRuntimeProfile
		want    string
	}{
		{profile, "sha256:9280365fa1cf11294ef7450ab633bc9b802756b4213fdfd5ecff0d96321f5645"},
		{&config.AcceleratorRuntimeProfile{}, "sha256:72e2240367c066f6d1cc7ae0b2aa042220e8bd6af3733768d30b335621d4b469"},
		{nil, ""},
	} {
		if got := ConfigDigest(tc.profile); got != tc.want {
			t.Errorf("config digest of %+v = %s, want %s", tc.profile, got, tc.want)
		}
	}
}

// The digest covers every field of a profile, under the Go name and with the
// type the profile has, in the profile's order.
func TestConfigDigestCoversEveryProfileField(t *testing.T) {
	sameFields(t, reflect.TypeFor[config.AcceleratorRuntimeProfile](), reflect.TypeFor[digestProfile](), map[reflect.Type]reflect.Type{
		reflect.TypeFor[[]config.AcceleratorActionPolicy](): reflect.TypeFor[[]digestActionPolicy](),
	})
	sameFields(t, reflect.TypeFor[config.AcceleratorActionPolicy](), reflect.TypeFor[digestActionPolicy](), nil)
}

func sameFields(t *testing.T, profile, digest reflect.Type, digestTypes map[reflect.Type]reflect.Type) {
	t.Helper()
	if profile.NumField() != digest.NumField() {
		t.Fatalf("%s has %d fields, %s %d", profile, profile.NumField(), digest, digest.NumField())
	}
	for i := range profile.NumField() {
		field, frozen := profile.Field(i), digest.Field(i)
		want := field.Type
		if replaced, ok := digestTypes[want]; ok {
			want = replaced
		}
		if field.Name != frozen.Name || frozen.Type != want || frozen.Tag != "" {
			t.Errorf("field %d of %s is %s %s, of %s %s %s `%s`", i, profile, field.Name, field.Type, digest, frozen.Name, frozen.Type, frozen.Tag)
		}
	}
}
