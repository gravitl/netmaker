package models

import (
	"testing"
	"time"

	"github.com/gravitl/netmaker/schema"
)

// Regression test for #4251: updating a host via the API must not clear
// netclient-reported fields (CreatedAt, OSVersion) that the API payload
// does not carry. ConvertAPIHostToNMHost preserves OS/OSFamily/
// KernelVersion from the current host; CreatedAt and OSVersion must
// survive the same round-trip.
func TestConvertAPIHostToNMHostPreservesCreatedAtAndOSVersion(t *testing.T) {
	createdAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	currentHost := &schema.Host{
		CreatedAt:     createdAt,
		OS:            "linux",
		OSFamily:      "debian",
		OSVersion:     "12.5",
		KernelVersion: "6.1.0",
		OwnerUsername: "alice",
	}

	cases := []struct {
		name string
		api  *ApiHost
	}{
		{"omitted os_version", &ApiHost{Name: "renamed"}},
		{"hostile os_version in payload", &ApiHost{Name: "renamed", OSVersion: "9.9"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.api.ConvertAPIHostToNMHost(currentHost)
			if !got.CreatedAt.Equal(createdAt) {
				t.Errorf("CreatedAt = %v, want %v (cleared by host update)", got.CreatedAt, createdAt)
			}
			if got.OSVersion != currentHost.OSVersion {
				t.Errorf("OSVersion = %q, want %q (preserved from current host)", got.OSVersion, currentHost.OSVersion)
			}
			if got.Name != "renamed" {
				t.Errorf("Name = %q, want %q (payload edit must still apply)", got.Name, "renamed")
			}
		})
	}
}

// The outbound conversion must expose OSVersion, or clients can never
// round-trip it (the GET side of #4251).
func TestNewApiHostFromSchemaHostExposesOSVersion(t *testing.T) {
	h := &schema.Host{OSVersion: "12.5", OS: "linux"}
	got := NewApiHostFromSchemaHost(h, false)
	if got.OSVersion != "12.5" {
		t.Errorf("ApiHost.OSVersion = %q, want %q", got.OSVersion, "12.5")
	}
}
