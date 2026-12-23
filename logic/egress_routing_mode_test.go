package logic

import (
	"testing"

	"github.com/gravitl/netmaker/schema"
	"gorm.io/datatypes"
)

func TestNormalizeAndValidateRoutingMode(t *testing.T) {
	if NormalizeEgressRoutingMode("") != schema.IPRouting {
		t.Fatal("empty mode must default to ip_routing")
	}
	e := schema.Egress{Range: "10.0.0.0/24", RoutingMode: schema.AppProxy}
	if err := ValidateEgressRoutingMode(e); err == nil {
		t.Fatal("app_proxy on CIDR egress must fail")
	}
	e = schema.Egress{
		Domains:     datatypes.JSONSlice[string]{"api.github.com"},
		RoutingMode: schema.AppProxy,
	}
	if err := ValidateEgressRoutingMode(e); err != nil {
		t.Fatal(err)
	}
	if !IsAppProxyEgress(e) {
		t.Fatal("expected app proxy egress")
	}
	e.RoutingMode = "nope"
	if err := ValidateEgressRoutingMode(e); err == nil {
		t.Fatal("unknown routing_mode must fail")
	}
}

func TestHasEgressDomainAnsSkipsAppProxy(t *testing.T) {
	e := schema.Egress{
		Domains:     datatypes.JSONSlice[string]{"api.github.com"},
		RoutingMode: schema.AppProxy,
	}
	SetEgressDomainAnsForDomain(&e, "api.github.com", []string{"1.2.3.4/32"})
	if HasEgressDomainAns(e) {
		t.Fatal("app proxy must not publish public domain answers")
	}
}
