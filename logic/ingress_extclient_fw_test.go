package logic

import (
	"net"
	"testing"

	"github.com/google/uuid"
	"github.com/gravitl/netmaker/models"
)

func TestGetAllResourcesExtClientFwRulesOnGw_AllowsConfigFileToNodes(t *testing.T) {
	infra := models.Node{
		CommonNode: models.CommonNode{
			ID:      uuid.New(),
			Address: net.IPNet{IP: net.ParseIP("100.64.0.5"), Mask: net.CIDRMask(32, 32)},
		},
	}
	userDevice := models.Node{
		CommonNode: models.CommonNode{
			ID:      uuid.New(),
			Address: net.IPNet{IP: net.ParseIP("100.64.0.9"), Mask: net.CIDRMask(32, 32)},
		},
		OwnerID: "alice",
	}
	configFile := models.ConvertToStaticNode(models.ExtClient{
		ClientID:        "laptop",
		Address:         "100.64.0.20",
		Enabled:         true,
		ExtraAllowedIPs: []string{"192.168.50.0/24"},
	})
	rac := models.ConvertToStaticNode(models.ExtClient{
		ClientID:             "rac-user",
		Address:              "100.64.0.21",
		Enabled:              true,
		RemoteAccessClientID: "mac",
		OwnerID:              "bob",
	})
	disabled := models.ConvertToStaticNode(models.ExtClient{
		ClientID: "offline",
		Address:  "100.64.0.22",
		Enabled:  false,
	})

	rules := getAllResourcesExtClientFwRulesOnGw([]models.Node{infra, userDevice, configFile, rac, disabled})
	if !fwRulesAllow(rules, "100.64.0.20/32", "100.64.0.5/32") {
		t.Fatalf("config file must reach the infra node, got %+v", rules)
	}
	if !fwRulesAllow(rules, "100.64.0.5/32", "100.64.0.20/32") {
		t.Fatalf("infra node must reach the config file, got %+v", rules)
	}
	if !fwRulesAllow(rules, "100.64.0.5/32", "192.168.50.0/24") {
		t.Fatalf("infra node must reach ExtraAllowedIPs behind the config file, got %+v", rules)
	}
	other := models.ConvertToStaticNode(models.ExtClient{
		ClientID:        "site-box",
		Address:         "100.64.0.23",
		Enabled:         true,
		ExtraAllowedIPs: []string{"10.20.0.0/24"},
	})
	pairRules := getAllResourcesExtClientFwRulesOnGw([]models.Node{infra, configFile, other})
	if !fwRulesAllow(pairRules, "100.64.0.20/32", "100.64.0.23/32") {
		t.Fatalf("config file must reach the other config file overlay, got %+v", pairRules)
	}
	if !fwRulesAllow(pairRules, "100.64.0.20/32", "10.20.0.0/24") {
		t.Fatalf("access to an extclient must also allow its ExtraAllowedIPs, got %+v", pairRules)
	}
	if !fwRulesAllow(pairRules, "100.64.0.23/32", "192.168.50.0/24") {
		t.Fatalf("access to an extclient must also allow its ExtraAllowedIPs, got %+v", pairRules)
	}
	if fwRulesAllow(rules, "100.64.0.20/32", "100.64.0.9/32") || fwRulesAllow(rules, "100.64.0.9/32", "100.64.0.20/32") {
		t.Fatalf("All Resources must not grant a user device via config-file rules, got %+v", rules)
	}
	if fwRulesAllow(rules, "100.64.0.21/32", "100.64.0.5/32") {
		t.Fatalf("RAC clients stay on user policies, got %+v", rules)
	}
	if fwRulesAllow(rules, "100.64.0.22/32", "100.64.0.5/32") {
		t.Fatalf("disabled config files must not get resource rules, got %+v", rules)
	}
	for _, rule := range rules {
		if rule.DstIP.IP == nil {
			t.Fatalf("config-file rules must name a destination, got %+v", rule)
		}
		if rule.SrcIP.IP != nil && rule.SrcIP.String() == infra.NetworkRange.String() {
			t.Fatalf("must not use the mesh range as a source, got %+v", rule)
		}
	}
}

func TestAppendAllRsrcsClientExtraAllowedIPFwRules_AddsExtClientEgressRanges(t *testing.T) {
	infra := models.Node{
		CommonNode: models.CommonNode{
			ID:      uuid.New(),
			Address: net.IPNet{IP: net.ParseIP("100.64.0.5"), Mask: net.CIDRMask(32, 32)},
		},
	}
	userDevice := models.Node{
		CommonNode: models.CommonNode{
			ID:      uuid.New(),
			Address: net.IPNet{IP: net.ParseIP("100.64.0.9"), Mask: net.CIDRMask(32, 32)},
		},
		OwnerID: "alice",
	}
	allRsrc := models.ConvertToStaticNode(models.ExtClient{
		ClientID:        "laptop",
		Address:         "100.64.0.20",
		Enabled:         true,
		ExtraAllowedIPs: []string{"192.168.50.0/24"},
	})
	other := models.ConvertToStaticNode(models.ExtClient{
		ClientID:        "site-box",
		Address:         "100.64.0.23",
		Enabled:         true,
		ExtraAllowedIPs: []string{"10.20.0.0/24"},
	})

	rules := appendAllRsrcsClientExtraAllowedIPFwRules(nil, []models.Node{infra, userDevice, allRsrc, other}, map[string]struct{}{
		"laptop": {},
	})
	if !fwRulesAllow(rules, "100.64.0.20/32", "10.20.0.0/24") {
		t.Fatalf("all-resources config file must reach ExtraAllowedIPs of another extclient, got %+v", rules)
	}
	if !fwRulesAllow(rules, "100.64.0.5/32", "192.168.50.0/24") {
		t.Fatalf("infra node must reach ExtraAllowedIPs of an all-resources extclient, got %+v", rules)
	}
	if !fwRulesAllow(rules, "100.64.0.23/32", "192.168.50.0/24") {
		t.Fatalf("other config file must reach ExtraAllowedIPs of an all-resources extclient, got %+v", rules)
	}
	if fwRulesAllow(rules, "100.64.0.9/32", "192.168.50.0/24") {
		t.Fatalf("user devices must stay on user policies, got %+v", rules)
	}
	if fwRulesAllow(rules, "100.64.0.5/32", "10.20.0.0/24") {
		t.Fatalf("ExtraAllowedIPs of a client that is not all-resources must stay on the pairwise path, got %+v", rules)
	}
}

func TestIndexNonRACExtClientInTagMap_UntaggedJoinsAllResources(t *testing.T) {
	tagMap := map[models.TagID][]models.Node{
		"*": {{CommonNode: models.CommonNode{ID: uuid.New()}}},
	}
	untagged := models.ExtClient{
		ClientID: "laptop",
		Address:  "100.64.0.20",
		Enabled:  true,
	}
	tagged := models.ExtClient{
		ClientID: "site-box",
		Address:  "100.64.0.23",
		Enabled:  true,
		Tags:     map[models.TagID]struct{}{"site-a": {}},
	}
	rac := models.ExtClient{
		ClientID:             "rac-user",
		Address:              "100.64.0.21",
		Enabled:              true,
		RemoteAccessClientID: "mac",
	}

	IndexNonRACExtClientInTagMap(tagMap, untagged)
	IndexNonRACExtClientInTagMap(tagMap, tagged)
	IndexNonRACExtClientInTagMap(tagMap, rac)

	if !tagMapHasStatic(tagMap["*"], "laptop") {
		t.Fatalf("untagged config file must be in All Resources, got %+v", tagMap["*"])
	}
	if !tagMapHasStatic(tagMap["*"], "site-box") {
		t.Fatalf("tagged config file must be in All Resources, got %+v", tagMap["*"])
	}
	if tagMapHasStatic(tagMap["*"], "rac-user") {
		t.Fatalf("RAC clients must stay out of All Resources, got %+v", tagMap["*"])
	}
	if !tagMapHasStatic(tagMap["site-a"], "site-box") {
		t.Fatalf("tagged config file must be indexed by tag, got %+v", tagMap["site-a"])
	}
}

func fwRulesAllow(rules []models.FwRule, src, dst string) bool {
	for _, rule := range rules {
		if !rule.Allow {
			continue
		}
		if rule.SrcIP.String() == src && rule.DstIP.String() == dst {
			return true
		}
	}
	return false
}

func tagMapHasStatic(nodes []models.Node, clientID string) bool {
	for _, n := range nodes {
		if n.IsStatic && n.StaticNode.ClientID == clientID {
			return true
		}
	}
	return false
}
