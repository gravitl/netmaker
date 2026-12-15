package utils

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func withIP2LocationServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	old := ip2locationURL
	ip2locationURL = server.URL + "/"
	t.Cleanup(func() { ip2locationURL = old })
}

func TestGetGeoInfoFromIP2Location(t *testing.T) {
	t.Setenv("IP2LOCATION_API_KEY", "")
	withIP2LocationServer(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("ip"); got != "8.8.8.8" {
			t.Errorf("ip = %q, want 8.8.8.8", got)
		}
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("Authorization = %q, want none without a key", got)
		}
		_, _ = w.Write([]byte(`{"ip":"8.8.8.8","country_code":"US","country_name":"United States of America","latitude":37.38605,"longitude":-122.08385,"time_zone":"-08:00","asn":"15169","as":"Google LLC","is_proxy":false}`))
	})

	geo, err := getGeoInfoFromIP2Location(net.ParseIP("8.8.8.8"))
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if geo.IP != "8.8.8.8" || geo.CountryCode != "US" || geo.Location != "37.386050,-122.083850" || !geo.HasUsableGeo() {
		t.Fatalf("geo = %+v", geo)
	}
}

func TestGetGeoInfoFromIP2LocationOwnAddressAndKey(t *testing.T) {
	t.Setenv("IP2LOCATION_API_KEY", "test-key")
	withIP2LocationServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("ip") {
			t.Errorf("unexpected ip parameter in %q", r.URL.String())
		}
		if r.URL.Query().Has("key") {
			t.Errorf("key must not be sent in the URL: %q", r.URL.String())
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q, want the bearer key", got)
		}
		_, _ = w.Write([]byte(`{"ip":"203.0.113.7","country_code":"DE","latitude":50.11552,"longitude":8.68417}`))
	})

	geo, err := getGeoInfoFromIP2Location()
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if geo.IP != "203.0.113.7" || geo.CountryCode != "DE" {
		t.Fatalf("geo = %+v", geo)
	}
}

func TestGetGeoInfoFromIP2LocationUnknownAndErrors(t *testing.T) {
	t.Setenv("IP2LOCATION_API_KEY", "")
	withIP2LocationServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ip") == "10.0.0.1" {
			_, _ = w.Write([]byte(`{"ip":"10.0.0.1","country_code":"-","latitude":0,"longitude":0}`))
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"error_code":10007,"error_message":"Daily quota exceeded"}}`))
	})

	geo, err := getGeoInfoFromIP2Location(net.ParseIP("10.0.0.1"))
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if geo.CountryCode != "" || geo.HasUsableGeo() {
		t.Fatalf("private address should have no usable geo: %+v", geo)
	}

	if _, err := getGeoInfoFromIP2Location(net.ParseIP("8.8.8.8")); err == nil {
		t.Fatal("expected an error for a 429 answer")
	}
}
