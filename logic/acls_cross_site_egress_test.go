package logic

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/google/uuid"
	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
	"gorm.io/datatypes"
)

func TestCrossSiteEgressIPNetPairs_skipsReflexive(t *testing.T) {
	_, a, _ := net.ParseCIDR("10.110.0.0/20")
	_, b, _ := net.ParseCIDR("10.104.0.0/20")
	srcs := []net.IPNet{*a, *b}
	dsts := []net.IPNet{*a, *b}
	pairs := crossSiteEgressIPNetPairs(srcs, dsts)
	if len(pairs) != 2 {
		t.Fatalf("expected 2 cross pairs, got %d", len(pairs))
	}
}

func TestGetEgressAclRulesForTargetNode_VirtualNAT(t *testing.T) {
	srcID, dstID := uuid.New(), uuid.New()
	origEgress, origPolicies, origNode := getEgressByID, getNetworkAccessDevicePolicies, getNodeByIDForEgressFw
	t.Cleanup(func() {
		getEgressByID, getNetworkAccessDevicePolicies, getNodeByIDForEgressFw = origEgress, origPolicies, origNode
	})
	getEgressByID = func(id string) (schema.Egress, error) {
		e := schema.Egress{ID: id, Status: true, Nat: true, Mode: schema.VirtualNAT}
		switch id {
		case "src-egress":
			e.Range, e.VirtualRange, e.Nodes = "192.0.2.0/25", "192.0.2.128/25", datatypes.JSONMap{srcID.String(): true}
		case "dst-egress":
			e.Range, e.VirtualRange, e.Nodes = "198.51.100.0/24", "203.0.113.0/24", datatypes.JSONMap{dstID.String(): true}
		default:
			return e, errors.New("not found")
		}
		return e, nil
	}
	getNodeByIDForEgressFw = func(string) (models.Node, error) { return models.Node{}, errors.New("not found") }
	for _, tt := range []struct {
		name, selected, rule, want string
		dir                        schema.AllowedTrafficDirection
		target                     uuid.UUID
	}{
		{"non-owner destination uses virtual range", "", "s2s#xs0", "203.0.113.0/24", schema.TrafficDirectionUni, srcID},
		{"owner destination keeps range", "", "s2s#xs0", "198.51.100.0/24", schema.TrafficDirectionUni, dstID},
		{"non-owner selected ip maps into virtual range", "198.51.100.10/32", "s2s#xs0", "203.0.113.10/32", schema.TrafficDirectionUni, srcID},
		{"reverse leg destination is the virtual range", "", "s2s-reverse#xs0", "192.0.2.128/25", schema.TrafficDirectionBi, dstID},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dst := []models.AclPolicyTag{{ID: schema.EgressID, Value: "dst-egress"}}
			if tt.selected != "" {
				dst = append(dst, models.AclPolicyTag{ID: schema.NetmakerIPAclID, Value: tt.selected})
			}
			getNetworkAccessDevicePolicies = func(context.Context, schema.NetworkID) []models.Acl {
				return []models.Acl{{ID: "s2s", Enabled: true, AllowedDirection: tt.dir, Proto: schema.ALL,
					Src: []models.AclPolicyTag{{ID: schema.EgressID, Value: "src-egress"}}, Dst: dst}}
			}
			rules := getEgressAclRulesForTargetNode(db.WithContext(context.Background()), models.Node{CommonNode: models.CommonNode{ID: tt.target, Network: "n1"}})
			if rule, ok := rules[tt.rule]; !ok || len(rule.Dst) != 1 || rule.Dst[0].String() != tt.want {
				t.Errorf("expected %s destination %s, got %v", tt.rule, tt.want, rules)
			}
		})
	}
}

func TestGetEgressDefaultAllowAllFwRule(t *testing.T) {
	_, mesh, _ := net.ParseCIDR("100.64.0.0/16")
	_, lan, _ := net.ParseCIDR("10.104.0.0/20")
	n := models.Node{
		CommonNode: models.CommonNode{
			ID:      uuid.New(),
			Network: "n1",
			NetworkRange: net.IPNet{
				IP:   mesh.IP,
				Mask: mesh.Mask,
			},
		},
		EgressDetails: models.EgressDetails{
			IsEgressGateway: true,
			EgressGatewayRequest: models.EgressGatewayRequest{
				Ranges: []string{"10.104.0.0/20"},
			},
		},
	}
	r, ok := GetEgressDefaultAllowAllFwRule(n)
	if !ok {
		t.Fatal("expected rule")
	}
	if len(r.IPList) != 1 || r.IPList[0].String() != "100.64.0.0/16" {
		t.Fatalf("mesh src: got %v", r.IPList)
	}
	if len(r.Dst) != 1 || r.Dst[0].String() != lan.String() {
		t.Fatalf("lan dst: got %v", r.Dst)
	}
}

func TestGetEgressDefaultAllowAllFwRule_notEgress(t *testing.T) {
	n := models.Node{}
	_, ok := GetEgressDefaultAllowAllFwRule(n)
	if ok {
		t.Fatal("expected false")
	}
}
