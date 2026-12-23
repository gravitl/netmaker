package logic

import "testing"

func TestHostSupportsPQC(t *testing.T) {
	cases := []struct {
		version string
		want    bool
	}{
		{version: "dev", want: true},
		{version: "v1.8.5", want: true},
		{version: "1.8.5", want: true},
		{version: "v1.8.6", want: true},
		{version: "v1.9.0", want: true},
		{version: "v1.8.4", want: false},
		{version: "v1.8.0", want: false},
		{version: "v1.7.9", want: false},
		{version: "", want: false},
		{version: "not-a-version", want: false},
	}
	for _, tc := range cases {
		if got := HostSupportsPQC(tc.version); got != tc.want {
			t.Errorf("HostSupportsPQC(%q) = %v, want %v", tc.version, got, tc.want)
		}
	}
}
