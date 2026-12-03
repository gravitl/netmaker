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
	origEgressByID := getEgressByID
	origPolicies := getNetworkAccessDevicePolicies
	origNode := getNodeByIDForEgressFw
	t.Cleanup(func() {
		getEgressByID, getNetworkAccessDevicePolicies, getNodeByIDForEgressFw = origEgressByID, origPolicies, origNode
	})
	getEgressByID = func(id string) (schema.Egress, error) {
		egresses := map[string]schema.Egress{
			"src-egress": {ID: id, Status: true, Nat: true, Mode: schema.VirtualNAT, Range: "192.0.2.0/25",
				VirtualRange: "192.0.2.128/25", Nodes: datatypes.JSONMap{srcID.String(): true}},
			"dst-egress": {ID: id, Status: true, Nat: true, Mode: schema.VirtualNAT, Range: "198.51.100.0/24",
				VirtualRange: "203.0.113.0/24", Nodes: datatypes.JSONMap{dstID.String(): true}},
		}
		if e, ok := egresses[id]; ok {
			return e, nil
		}
		return schema.Egress{}, errors.New("not found")
	}
	getNodeByIDForEgressFw = func(string) (models.Node, error) { return models.Node{}, errors.New("not found") }
	direction := models.TrafficDirectionUni
	getNetworkAccessDevicePolicies = func(context.Context, schema.NetworkID) []models.Acl {
		return []models.Acl{{
			ID: "s2s", Enabled: true, AllowedDirection: direction, Proto: models.ALL,
			Src: []models.AclPolicyTag{{ID: models.EgressID, Value: "src-egress"}},
			Dst: []models.AclPolicyTag{{ID: models.EgressID, Value: "dst-egress"}},
		}}
	}
	for _, tt := range []struct {
		name, ruleID, wantDst string
		direction             models.AllowedTrafficDirection
		target                uuid.UUID
	}{
		{"non-owner forward destination", "s2s#xs0", "203.0.113.0/24", models.TrafficDirectionUni, srcID},
		{"owner forward destination", "s2s#xs0", "198.51.100.0/24", models.TrafficDirectionUni, dstID},
		{"non-owner reverse destination", "s2s-reverse#xs0", "192.0.2.128/25", models.TrafficDirectionBi, dstID},
	} {
		t.Run(tt.name, func(t *testing.T) {
			direction = tt.direction
			node := models.Node{CommonNode: models.CommonNode{ID: tt.target, Network: "n1"}}
			rule := getEgressAclRulesForTargetNode(db.WithContext(context.Background()), node)[tt.ruleID]
			if len(rule.Dst) != 1 || rule.Dst[0].String() != tt.wantDst {
				t.Errorf("expected destination %s, got %v", tt.wantDst, rule.Dst)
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
