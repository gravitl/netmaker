package logic

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gravitl/netmaker/db"
	dbtypes "github.com/gravitl/netmaker/db/types"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"github.com/gravitl/netmaker/servercfg"
	"gorm.io/datatypes"
)

var GetFwRulesForNodeAndPeerOnGw = getFwRulesForNodeAndPeerOnGw

var GetTagMapWithNodesByNetwork = getTagMapWithNodesByNetwork

// GetTagMapWithNetworkNodes builds the tag map from nodes the caller already loaded.
var GetTagMapWithNetworkNodes = getTagMapWithNetworkNodes
var getEgressByID = func(egressID string) (schema.Egress, error) {
	e := schema.Egress{ID: egressID}
	err := e.Get(db.WithContext(context.TODO()))
	return e, err
}
var getEgressByNetwork = func(network string) ([]schema.Egress, error) {
	e := schema.Egress{Network: network}
	return e.ListByNetwork(db.WithContext(context.Background()))
}
var getNetworkAccessDevicePolicies = func(ctx context.Context, netID schema.NetworkID) []models.Acl {
	return ListNetworkAccessDevicePolicies(ctx, netID)
}

// listNetworkExtClients fetches all extclients in a network; tests may override.
var listNetworkExtClients = func(ctx context.Context, network string) ([]models.ExtClient, error) {
	return GetNetworkExtClients(ctx, network)
}

// getNodeByID fetches a node by its UUID; tests may override.
var getNodeByID = func(uuid string) (models.Node, error) {
	return GetNodeByID(uuid)
}

// getNodesByIDs batch-fetches nodes by UUID; tests may override.
var getNodesByIDs = func(ctx context.Context, ids []string) (map[string]models.Node, error) {
	return GetNodesByIDs(ctx, ids)
}

// listNetworkNodes lists mesh nodes in a network; tests may override.
var listNetworkNodes = func(ctx context.Context, network string) ([]models.Node, error) {
	return GetNetworkNodes(ctx, network)
}

// getNodeByIDForEgressFw resolves routing-node mesh addresses for NAT-aware egress firewall rules (tests may override).
var getNodeByIDForEgressFw = GetNodeByID

var GetEgressUserRulesForNode = func(ctx context.Context, targetnode *models.Node,
	rules map[string]models.AclRule) map[string]models.AclRule {
	return rules
}
var GetUserAclRulesForNode = func(ctx context.Context, targetnode *models.Node,
	rules map[string]models.AclRule) map[string]models.AclRule {
	return rules
}

var GetUserGrpMap = func(ctx context.Context) map[schema.UserGroupID]map[string]struct{} {
	return map[schema.UserGroupID]map[string]struct{}{}
}

func NormalizeAndValidateAclAccessType(acl *models.Acl) error {
	switch acl.AccessType {
	case "":
		acl.AccessType = schema.NetworkAccess
	case schema.NetworkAccess:
	case schema.ManagedAccess:
		if acl.ServiceType != models.ManagedSSH {
			return fmt.Errorf("invalid service type %q for managed access policies", acl.ServiceType)
		}
		acl.Proto = schema.TCP
		acl.Port = []string{}
		acl.AllowedDirection = schema.TrafficDirectionUni
	default:
		return fmt.Errorf("invalid access_type %q (valid: %s, %s)",
			acl.AccessType, schema.NetworkAccess, schema.ManagedAccess)
	}
	return nil
}

func ValidateNetworkAccessAcl(acl models.Acl) error {
	if acl.ServiceType == models.ManagedSSH {
		return fmt.Errorf("service type %q requires managed access", acl.ServiceType)
	}
	if len(acl.SSHUsers) > 0 {
		return errors.New("ssh_users is only valid on a managed access policy")
	}
	return nil
}

func GetStaticUserNodesByNetwork(ctx context.Context, network schema.NetworkID) (staticNodes []models.Node) {
	extClients, err := GetAllExtClients(ctx)
	if err != nil {
		return
	}
	for _, extI := range extClients {
		if extI.Network == network.String() && extI.RemoteAccessClientID != "" {
			staticNodes = append(staticNodes, models.ConvertToStaticNode(extI))
		}
	}
	return
}

func ValidateManagedAccessAcl(acl models.Acl) error {
	if acl.ServiceType != models.ManagedSSH {
		return fmt.Errorf("invalid service type %q for managed access policies", acl.ServiceType)
	}
	if acl.Proto != schema.TCP {
		return errors.New("a managed access policy must use the tcp protocol")
	}
	if len(acl.Port) > 0 {
		return errors.New("a managed access policy does not take ports")
	}
	if acl.AllowedDirection != schema.TrafficDirectionUni {
		return errors.New("a managed access policy must be unidirectional (source to destination only)")
	}

	for _, src := range acl.Src {
		switch src.ID {
		case schema.UserAclID, schema.UserGroupAclID, schema.NodeTagID, schema.NodeID:
		default:
			return fmt.Errorf("invalid source type %q for managed access policies", src.ID)
		}
	}
	for _, dst := range acl.Dst {
		switch dst.ID {
		case schema.NodeTagID, schema.NodeID:
		default:
			return fmt.Errorf("invalid destination type %q for managed access policies", dst.ID)
		}
	}
	return ValidateSSHUsers(acl.SSHUsers)
}

func ValidateSSHUsers(users []string) error {
	if len(users) == 0 {
		return errors.New("ssh_users is required on a managed access policy")
	}
	for _, u := range users {
		if u == "" || u != strings.TrimSpace(u) {
			return fmt.Errorf("ssh_users: invalid value %q", u)
		}
		if strings.HasPrefix(u, models.SSHUserNamespace) {
			if !slices.Contains(models.SSHUserSpecials, u) {
				return fmt.Errorf("ssh_users: %q is not a known special value (valid: %s)",
					u, strings.Join(models.SSHUserSpecials, ", "))
			}
			if len(users) != 1 {
				return fmt.Errorf("ssh_users: %q cannot be combined with other values", u)
			}
			continue
		}

		if strings.Contains(u, ":") {
			return fmt.Errorf("ssh_users: %q is not a valid OS username", u)
		}
	}
	return nil
}

func GetSshAuthorizedIdentitiesForNode(ctx context.Context, targetnode *models.Node) map[string]models.SSHAuthorizedIdentity {
	if !GetManageSSH(ctx) {
		return map[string]models.SSHAuthorizedIdentity{}
	}
	osUsersByAddr := make(map[string]map[string]struct{})
	netID := schema.NetworkID(targetnode.Network)
	policies := ListManagedAccessAcls(ctx, netID)
	if len(policies) == 0 {
		return map[string]models.SSHAuthorizedIdentity{}
	}

	var targetNodeTags map[models.TagID]struct{}
	if targetnode.Mutex != nil {
		targetnode.Mutex.Lock()
		targetNodeTags = maps.Clone(targetnode.Tags)
		targetnode.Mutex.Unlock()
	} else {
		targetNodeTags = maps.Clone(targetnode.Tags)
	}
	if targetNodeTags == nil {
		targetNodeTags = make(map[models.TagID]struct{})
	}
	targetNodeTags[models.TagID(targetnode.ID.String())] = struct{}{}

	grant := func(addr net.IP, osUsers map[string]struct{}) {
		if addr == nil || addr.IsUnspecified() || len(osUsers) == 0 {
			return
		}
		key := peerAddrKey(addr)
		set, ok := osUsersByAddr[key]
		if !ok {
			set = make(map[string]struct{}, len(osUsers))
			osUsersByAddr[key] = set
		}
		maps.Copy(set, osUsers)
	}

	var (
		userGrpMap  map[schema.UserGroupID]map[string]struct{}
		userNodes   []models.Node
		tagNodesMap map[models.TagID][]models.Node
	)

	for _, acl := range policies {
		if !acl.Enabled || acl.ServiceType != models.ManagedSSH {
			continue
		}
		if !aclTagsMatchNode(acl.Dst, targetNodeTags) {
			continue
		}
		// An empty ssh_users grants nothing.
		sshUsers := make(map[string]struct{}, len(acl.SSHUsers))
		for _, osUser := range acl.SSHUsers {
			sshUsers[osUser] = struct{}{}
		}

		switch acl.RuleType {
		case schema.UserPolicy:
			if userNodes == nil {
				userNodes = GetStaticUserNodesByNetwork(ctx, netID)
				userNodes = append(userNodes, ListUserDevicesByNetwork(ctx, netID.String())...)
			}
			allSrcUsers := false
			allowedUsernames := make(map[string]struct{})
			for _, src := range acl.Src {
				switch src.ID {
				case schema.UserAclID:
					if src.Value == "*" {
						allSrcUsers = true
						continue
					}
					allowedUsernames[src.Value] = struct{}{}
				case schema.UserGroupAclID:
					if userGrpMap == nil {
						userGrpMap = GetUserGrpMap(ctx)
					}
					if usersMap, ok := userGrpMap[schema.UserGroupID(src.Value)]; ok {
						for userName := range usersMap {
							allowedUsernames[userName] = struct{}{}
						}
					}
				}
			}
			for _, userNode := range userNodes {
				if userNode.IsStatic {
					if !userNode.StaticNode.Enabled {
						continue
					}
				} else if !userNode.Connected {
					continue
				}
				if !allSrcUsers {
					if _, ok := allowedUsernames[NodeOwnerUsername(&userNode)]; !ok {
						continue
					}
				}
				grant(userNode.Address.IP, sshUsers)
				grant(userNode.Address6.IP, sshUsers)
			}
		case schema.DevicePolicy:
			if tagNodesMap == nil {
				tagNodesMap = GetTagMapWithNodesByNetwork(ctx, netID, true)
			}
			seen := make(map[string]struct{})
			for _, src := range acl.Src {
				if src.ID != schema.NodeID && src.ID != schema.NodeTagID {
					continue
				}
				for _, n := range tagNodesMap[models.TagID(src.Value)] {
					var dedupeKey string
					if n.IsStatic {
						dedupeKey = n.StaticNode.ClientID
					} else {
						dedupeKey = n.ID.String()
					}
					if _, ok := seen[dedupeKey]; ok {
						continue
					}
					seen[dedupeKey] = struct{}{}
					// Never grant a node SSH access to itself, however the
					// match happened (wildcard, a shared tag, an explicit
					// same-node Src). A node connecting to its own address
					// doesn't prove it's really a remote WireGuard peer -
					// unlike every other peer, any local, unprivileged
					// process on the target can reach the target's own
					// address directly, without ever going through
					// WireGuard, bypassing the source-IP trust Managed SSH
					// otherwise relies on entirely.
					if !n.IsStatic && n.ID.String() == targetnode.ID.String() {
						continue
					}
					if n.IsStatic {
						if !n.StaticNode.Enabled {
							continue
						}
						grant(n.StaticNode.AddressIPNet4().IP, sshUsers)
						grant(n.StaticNode.AddressIPNet6().IP, sshUsers)
					} else {
						grant(n.Address.IP, sshUsers)
						grant(n.Address6.IP, sshUsers)
					}
				}
			}
		}
	}

	result := make(map[string]models.SSHAuthorizedIdentity, len(osUsersByAddr))
	for addr, set := range osUsersByAddr {
		osUsers := make([]string, 0, len(set))
		for osUser := range set {
			osUsers = append(osUsers, osUser)
		}
		result[addr] = models.SSHAuthorizedIdentity{OsUsers: osUsers}
	}
	return result
}

func aclTagsMatchNode(tags []models.AclPolicyTag, nodeTags map[models.TagID]struct{}) bool {
	values := ConvAclTagToValueMap(tags)
	if _, all := values["*"]; all {
		return true
	}
	for nodeTag := range nodeTags {
		if _, ok := values[nodeTag.String()]; ok {
			return true
		}
	}
	return false
}

func peerAddrKey(addr net.IP) string {
	bits := 32
	if addr.To4() == nil {
		bits = 128
	}
	return fmt.Sprintf("%s/%d", addr.String(), bits)
}

var GetFwRulesForUserNodesOnGw = func(ctx context.Context, node models.Node, nodes []models.Node) (rules []models.FwRule) { return }

// Host-backed user devices are real nodes, so unlike the static user hooks above
// these emit rules keyed on the device's own overlay address.
var GetUserDeviceEgressRulesForNode = func(ctx context.Context, targetnode *models.Node,
	networkNodes []models.Node, rules map[string]models.AclRule) map[string]models.AclRule {
	return rules
}
var GetUserDeviceAclRulesForNode = func(ctx context.Context, g *PeerGraph, targetnode *models.Node,
	networkNodes []models.Node, rules map[string]models.AclRule) map[string]models.AclRule {
	return rules
}

var GetFwRulesForUserDevicesOnGw = func(ctx context.Context, node models.Node, nodes []models.Node) (rules []models.FwRule) {
	return
}

func getEgressToEgressPoliciesForNode(ctx context.Context, targetnode models.Node) []models.Acl {
	policies := getNetworkAccessDevicePolicies(ctx, schema.NetworkID(targetnode.Network))
	filtered := make([]models.Acl, 0)
	for _, policy := range policies {
		if !policy.Enabled {
			continue
		}
		if !isEgressToEgressPolicyForTarget(policy, targetnode) {
			continue
		}
		filtered = append(filtered, policy)
	}
	return filtered
}

func isEgressToEgressPolicyForTarget(policy models.Acl, targetnode models.Node) bool {
	srcEgresses := getEgressesFromPolicyTags(policy.Src, targetnode.Network)
	if len(srcEgresses) == 0 {
		return false
	}
	dstEgresses := getEgressesFromPolicyTags(policy.Dst, targetnode.Network)
	if len(dstEgresses) == 0 {
		return false
	}
	targetRoutesSrcEgress := targetNodeRoutesAnyEgress(targetnode, srcEgresses)
	targetRoutesDstEgress := targetNodeRoutesAnyEgress(targetnode, dstEgresses)
	// Both Uni and Bi policies require a forward rule on EVERY node the packet
	// traverses, i.e. both the src-egress router AND the dst-egress router.
	// (Bi additionally needs a reverse leg, emitted further down the pipeline.)
	// Only skip when this node hosts neither egress and therefore would never
	// see the packet.
	return targetRoutesSrcEgress || targetRoutesDstEgress
}

func getEgressesFromPolicyTags(tags []models.AclPolicyTag, network string) []schema.Egress {
	egresses := make([]schema.Egress, 0)
	seen := make(map[string]struct{})
	for _, tag := range tags {
		switch {
		case tag.Value == "*":
			list, err := getEgressByNetwork(network)
			if err != nil {
				continue
			}
			for _, e := range list {
				if _, ok := seen[e.ID]; ok {
					continue
				}
				seen[e.ID] = struct{}{}
				egresses = append(egresses, e)
			}
		case tag.ID == schema.EgressID || tag.ID == schema.EgressRange:
			e, err := getEgressByID(tag.Value)
			if err != nil {
				continue
			}
			if _, ok := seen[e.ID]; ok {
				continue
			}
			seen[e.ID] = struct{}{}
			egresses = append(egresses, e)
		}
	}
	return egresses
}

// srcEgressSiteNets returns the site addresses admitted from the non-NAT
// egresses a policy src names, narrowed to its selected ip entries.
func srcEgressSiteNets(src []models.AclPolicyTag) (ip4, ip6 []net.IPNet) {
	egresses := make([]schema.Egress, 0, len(src))
	for _, tag := range src {
		if (tag.ID != schema.EgressID && tag.ID != schema.EgressRange) || tag.Value == "*" {
			continue
		}
		e, err := getEgressByID(tag.Value)
		if err != nil || !e.Status {
			continue
		}
		egresses = append(egresses, e)
	}
	// A NAT egress rewrites the source before the packet reaches the peer, so
	// its range never matches there; only the non-NAT ones get a rule.
	egresses = slices.DeleteFunc(egresses, func(e schema.Egress) bool { return e.Nat })
	if len(egresses) == 0 {
		return
	}
	if ip4, ip6 = getSelectedEgressIPNets(src); len(ip4) > 0 || len(ip6) > 0 {
		return
	}
	for _, e := range egresses {
		AppendEgressPolicyRange(e, e.Range, &ip4, &ip6)
	}
	// A default route as source matches every packet, including user devices
	// that their own user policies decide about.
	return withoutDefaultRouteIPNets(ip4), withoutDefaultRouteIPNets(ip6)
}

// withoutDefaultRouteIPNets returns nets without the default routes, which
// match every packet on their own.
func withoutDefaultRouteIPNets(nets []net.IPNet) []net.IPNet {
	return slices.DeleteFunc(nets, isDefaultRouteIPNet)
}

func targetNodeRoutesAnyEgress(targetnode models.Node, egresses []schema.Egress) bool {
	for i := range egresses {
		if !egresses[i].Status {
			continue
		}
		if nodeRoutesEgress(&targetnode, &egresses[i]) {
			return true
		}
	}
	return false
}

// IsEgressRoutingPolicyAllowedForNodes reports whether `policy` permits a
// peering relationship (and corresponding mesh peer ACL rule) between `node`
// and `peer` on either side of an egress<->egress flow. WireGuard peering is
// inherently bidirectional: even a Uni "src-egress -> dst-egress" policy
// requires the src-router and dst-router hosts to complete a wg handshake so
// the tunnel can carry the one-way L4 traffic. The L4 direction (Uni vs Bi)
// is then enforced downstream by the FORWARD/INPUT rule generators, not at
// peer-allow time. We therefore accept the policy whenever EITHER side of the
// pair routes the matching egress, otherwise the dst-side router would never
// add the src-side router as a peer (callers query symmetrically as
// (X, Y) and (Y, X)) and the handshake would silently never occur.
func IsEgressRoutingPolicyAllowedForNodes(policy models.Acl, node, peer models.Node) bool {
	srcEgresses := getEgressesFromPolicyTags(policy.Src, node.Network)
	if len(srcEgresses) == 0 {
		return false
	}
	dstEgresses := getEgressesFromPolicyTags(policy.Dst, node.Network)
	if len(dstEgresses) == 0 {
		return false
	}

	nodeRoutesSrc := targetNodeRoutesAnyEgress(node, srcEgresses)
	nodeRoutesDst := targetNodeRoutesAnyEgress(node, dstEgresses)
	peerRoutesSrc := targetNodeRoutesAnyEgress(peer, srcEgresses)
	peerRoutesDst := targetNodeRoutesAnyEgress(peer, dstEgresses)

	forwardAllowed := nodeRoutesSrc && peerRoutesDst
	reverseAllowed := nodeRoutesDst && peerRoutesSrc
	return forwardAllowed || reverseAllowed
}

const egressSiteACLReverseSuffix = "-reverse"

// crossSiteEgressIPNetPairs yields (src,dst) pairs with distinct CIDR strings so downstream
// firewall generation does not expand reflexive allows (e.g. 10.110.0.0/20 -> 10.110.0.0/20)
// when multiple egress LANs are merged into one policy.
func isDefaultRouteIPNet(n net.IPNet) bool {
	ones, bits := n.Mask.Size()
	return ones == 0 && (bits == 32 || bits == 128)
}

func crossSiteEgressIPNetPairs(srcs, dsts []net.IPNet) []struct{ Src, Dst net.IPNet } {
	if len(srcs) == 0 || len(dsts) == 0 {
		return nil
	}
	var out []struct{ Src, Dst net.IPNet }
	for _, s := range srcs {
		// 0.0.0.0/0 and ::/0 as a site-to-site source match every packet,
		// including user devices that All Resources must not cover.
		if isDefaultRouteIPNet(s) {
			continue
		}
		for _, d := range dsts {
			if s.String() == d.String() {
				continue
			}
			out = append(out, struct{ Src, Dst net.IPNet }{s, d})
		}
	}
	return out
}

// egressSiteToSiteRuleKey returns the rules-map key for a site-to-site rule.
// The "#xs<idx>" suffix is always added (even for a single pair) so the key
// never collides with the main-loop's `acl.ID` (or `acl.ID-reverse`) rules,
// which are emitted from GetEgressRulesForNode for the same acl when its src
// also references mesh devices (NodeID/NodeTagID). Without the suffix the
// site-to-site rule would overwrite the device-mesh-IP rule under that key.
// The `total` arg is retained for call-site symmetry; idx is always used.
func egressSiteToSiteRuleKey(aclID string, reverse bool, idx int, _ int) string {
	suf := ""
	if reverse {
		suf = egressSiteACLReverseSuffix
	}
	return fmt.Sprintf("%s%s#xs%d", aclID, suf, idx)
}

func appendEgressSiteToSiteRules(
	rules map[string]models.AclRule,
	acl models.Acl,
	direction models.AllowedTrafficDirection,
	v4pairs, v6pairs []struct{ Src, Dst net.IPNet },
	reverse bool,
) {
	total := len(v4pairs) + len(v6pairs)
	if total == 0 {
		return
	}
	if len(v4pairs) == 1 && len(v6pairs) == 0 {
		id := egressSiteToSiteRuleKey(acl.ID, reverse, 0, 1)
		rules[id] = models.AclRule{
			ID:              id,
			AllowedProtocol: acl.Proto,
			AllowedPorts:    acl.Port,
			Direction:       direction,
			Allowed:         true,
			IPList:          []net.IPNet{v4pairs[0].Src},
			Dst:             []net.IPNet{v4pairs[0].Dst},
		}
		return
	}
	if len(v6pairs) == 1 && len(v4pairs) == 0 {
		id := egressSiteToSiteRuleKey(acl.ID, reverse, 0, 1)
		rules[id] = models.AclRule{
			ID:              id,
			AllowedProtocol: acl.Proto,
			AllowedPorts:    acl.Port,
			Direction:       direction,
			Allowed:         true,
			IP6List:         []net.IPNet{v6pairs[0].Src},
			Dst6:            []net.IPNet{v6pairs[0].Dst},
		}
		return
	}
	if len(v4pairs) == 1 && len(v6pairs) == 1 {
		id := egressSiteToSiteRuleKey(acl.ID, reverse, 0, 1)
		rules[id] = models.AclRule{
			ID:              id,
			AllowedProtocol: acl.Proto,
			AllowedPorts:    acl.Port,
			Direction:       direction,
			Allowed:         true,
			IPList:          []net.IPNet{v4pairs[0].Src},
			Dst:             []net.IPNet{v4pairs[0].Dst},
			IP6List:         []net.IPNet{v6pairs[0].Src},
			Dst6:            []net.IPNet{v6pairs[0].Dst},
		}
		return
	}
	idx := 0
	for _, p := range v4pairs {
		id := egressSiteToSiteRuleKey(acl.ID, reverse, idx, total)
		rules[id] = models.AclRule{
			ID:              id,
			AllowedProtocol: acl.Proto,
			AllowedPorts:    acl.Port,
			Direction:       direction,
			Allowed:         true,
			IPList:          []net.IPNet{p.Src},
			Dst:             []net.IPNet{p.Dst},
		}
		idx++
	}
	for _, p := range v6pairs {
		id := egressSiteToSiteRuleKey(acl.ID, reverse, idx, total)
		rules[id] = models.AclRule{
			ID:              id,
			AllowedProtocol: acl.Proto,
			AllowedPorts:    acl.Port,
			Direction:       direction,
			Allowed:         true,
			IP6List:         []net.IPNet{p.Src},
			Dst6:            []net.IPNet{p.Dst},
		}
		idx++
	}
}

// egressRouterIDs is every node that routes e: explicit e.Nodes plus nodes
// whose tags match e.Tags. target is included when it matches, even if it is
// absent from networkNodes.
func egressRouterIDs(e schema.Egress, networkNodes []models.Node, target models.Node) map[string]struct{} {
	routers := make(map[string]struct{})
	if !e.Status {
		return routers
	}
	for id := range e.Nodes {
		if id != "" {
			routers[id] = struct{}{}
		}
	}
	if len(e.Tags) == 0 {
		if nodeRoutesEgress(&target, &e) {
			if id := target.ID.String(); id != "" {
				routers[id] = struct{}{}
			}
		}
		return routers
	}
	for i := range networkNodes {
		if !nodeRoutesEgress(&networkNodes[i], &e) {
			continue
		}
		if id := networkNodes[i].ID.String(); id != "" {
			routers[id] = struct{}{}
		}
	}
	if nodeRoutesEgress(&target, &e) {
		if id := target.ID.String(); id != "" {
			routers[id] = struct{}{}
		}
	}
	return routers
}

// egressPairLeavesNode is true when targetID forwards this src→dst pair off-box.
// Pairs whose ranges both resolve only to targetID never leave the host.
// Routers come from e.Nodes and from e.Tags.
func egressPairLeavesNode(src, dst schema.Egress, srcRouters, dstRouters map[string]struct{}, targetID string) bool {
	if !src.Status || !dst.Status {
		return false
	}
	if src.ID != "" && src.ID == dst.ID {
		return false
	}
	_, srcHere := srcRouters[targetID]
	_, dstHere := dstRouters[targetID]
	if !srcHere && !dstHere {
		return false
	}
	if len(srcRouters) == 1 && len(dstRouters) == 1 && srcHere && dstHere {
		return false
	}
	return true
}

func meshNetsForRouterIDs(routers map[string]struct{}, excludeNodeID string) (ip4 []net.IPNet, ip6 []net.IPNet) {
	if len(routers) == 0 {
		return
	}
	fake := schema.Egress{Nodes: datatypes.JSONMap{}}
	for id := range routers {
		if id == "" || id == excludeNodeID {
			continue
		}
		fake.Nodes[id] = true
	}
	if len(fake.Nodes) == 0 {
		return
	}
	return meshNetsForEgressRouters([]schema.Egress{fake}, excludeNodeID)
}

// egressCIDRs is a parsed v4/v6 range list cached once per egress.
type egressCIDRs struct {
	v4, v6 []net.IPNet
}

// egressSideCIDRs returns the CIDRs of a pre-parsed egress range that this policy allows.
// Selected IPs replace the egress range, and only those that fall inside it.
func egressSideCIDRs(ranges egressCIDRs, selected4, selected6 []net.IPNet) (v4, v6 []net.IPNet) {
	if len(selected4) == 0 && len(selected6) == 0 {
		return ranges.v4, ranges.v6
	}
	for _, s := range selected4 {
		sel := s
		for _, r := range ranges.v4 {
			rng := r
			if cidrContainsCIDR(&rng, &sel) {
				v4 = append(v4, sel)
				break
			}
		}
	}
	for _, s := range selected6 {
		sel := s
		for _, r := range ranges.v6 {
			rng := r
			if cidrContainsCIDR(&rng, &sel) {
				v6 = append(v6, sel)
				break
			}
		}
	}
	return v4, v6
}

func appendUniqueIPNetPairs(dst []struct{ Src, Dst net.IPNet }, src []struct{ Src, Dst net.IPNet }, seen map[string]struct{}) []struct{ Src, Dst net.IPNet } {
	for _, p := range src {
		k := p.Src.String() + ">" + p.Dst.String()
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		dst = append(dst, p)
	}
	return dst
}

func getEgressAclRulesForTargetNode(ctx context.Context, targetnode models.Node) map[string]models.AclRule {
	rules := make(map[string]models.AclRule)
	policies := getEgressToEgressPoliciesForNode(ctx, targetnode)
	targetID := targetnode.ID.String()
	networkNodes, _ := listNetworkNodes(ctx, targetnode.Network)
	routerCache := make(map[string]map[string]struct{})
	// meshCache and rangeCache are filled on the first routersOf call for an
	// egress so the n² pair loop does not repeat GetNodeByID or CIDR parses.
	meshCache := make(map[string]egressCIDRs)
	rangeCache := make(map[string]egressCIDRs)
	routersOf := func(e schema.Egress) map[string]struct{} {
		if e.ID != "" {
			if s, ok := routerCache[e.ID]; ok {
				return s
			}
		}
		s := egressRouterIDs(e, networkNodes, targetnode)
		if e.ID != "" {
			routerCache[e.ID] = s
			var v4, v6 []net.IPNet
			AppendEgressPolicyRange(e, e.Range, &v4, &v6)
			rangeCache[e.ID] = egressCIDRs{v4: v4, v6: v6}
			m4, m6 := meshNetsForRouterIDs(s, targetID)
			meshCache[e.ID] = egressCIDRs{v4: m4, v6: m6}
		}
		return s
	}
	rangesOf := func(e schema.Egress) egressCIDRs {
		if e.ID != "" {
			if c, ok := rangeCache[e.ID]; ok {
				return c
			}
		}
		var v4, v6 []net.IPNet
		AppendEgressPolicyRange(e, e.Range, &v4, &v6)
		return egressCIDRs{v4: v4, v6: v6}
	}
	meshOf := func(e schema.Egress, routers map[string]struct{}) egressCIDRs {
		if e.ID != "" {
			if c, ok := meshCache[e.ID]; ok {
				return c
			}
		}
		m4, m6 := meshNetsForRouterIDs(routers, targetID)
		return egressCIDRs{v4: m4, v6: m6}
	}
	for _, acl := range policies {
		srcEgresses := getEgressesFromPolicyTags(acl.Src, targetnode.Network)
		dstEgresses := getEgressesFromPolicyTags(acl.Dst, targetnode.Network)
		if len(srcEgresses) == 0 || len(dstEgresses) == 0 {
			continue
		}
		// A node only needs a rule for this policy when it actually sits on the
		// packet path. For both Uni (src -> dst) and Bi traffic, that means
		// either it routes the src-egress (LAN behind it is the source) or it
		// routes the dst-egress (LAN behind it is the destination). The Bi-only
		// reverse leg is appended after the forward leg below.
		if !targetNodeRoutesAnyEgress(targetnode, srcEgresses) && !targetNodeRoutesAnyEgress(targetnode, dstEgresses) {
			continue
		}
		selSrc4, selSrc6 := getSelectedEgressIPNets(acl.Src)
		selDst4, selDst6 := getSelectedEgressIPNets(acl.Dst)

		seenFwd4 := make(map[string]struct{})
		seenFwd6 := make(map[string]struct{})
		seenRev4 := make(map[string]struct{})
		seenRev6 := make(map[string]struct{})
		var fwd4, fwd6, rev4, rev6 []struct{ Src, Dst net.IPNet }

		for _, srcE := range srcEgresses {
			srcRouters := routersOf(srcE)
			_, srcHere := srcRouters[targetID]
			for _, dstE := range dstEgresses {
				dstRouters := routersOf(dstE)
				_, dstHere := dstRouters[targetID]
				if !egressPairLeavesNode(srcE, dstE, srcRouters, dstRouters, targetID) {
					continue
				}
				src4, src6 := egressSideCIDRs(rangesOf(srcE), selSrc4, selSrc6)
				dst4, dst6 := egressSideCIDRs(rangesOf(dstE), selDst4, selDst6)

				// On the dst router, a NATed src egress arrives as the src
				// router's mesh address rather than the LAN range.
				fwdSrc4, fwdSrc6 := src4, src6
				if !srcHere && dstHere && srcE.Nat {
					if mesh := meshOf(srcE, srcRouters); len(mesh.v4) > 0 || len(mesh.v6) > 0 {
						fwdSrc4, fwdSrc6 = mesh.v4, mesh.v6
					}
				}
				fwd4 = appendUniqueIPNetPairs(fwd4, crossSiteEgressIPNetPairs(fwdSrc4, dst4), seenFwd4)
				fwd6 = appendUniqueIPNetPairs(fwd6, crossSiteEgressIPNetPairs(fwdSrc6, dst6), seenFwd6)

				if acl.AllowedDirection != schema.TrafficDirectionBi {
					continue
				}
				revSrc4, revSrc6 := dst4, dst6
				if srcHere && !dstHere && dstE.Nat {
					if mesh := meshOf(dstE, dstRouters); len(mesh.v4) > 0 || len(mesh.v6) > 0 {
						revSrc4, revSrc6 = mesh.v4, mesh.v6
					}
				}
				// Reverse destinations stay the original LAN / selected IPs.
				// The forward NAT substitution must not leak into this leg.
				rev4 = appendUniqueIPNetPairs(rev4, crossSiteEgressIPNetPairs(revSrc4, src4), seenRev4)
				rev6 = appendUniqueIPNetPairs(rev6, crossSiteEgressIPNetPairs(revSrc6, src6), seenRev6)
			}
		}

		if len(fwd4) == 0 && len(fwd6) == 0 && len(rev4) == 0 && len(rev6) == 0 {
			continue
		}
		appendEgressSiteToSiteRules(rules, acl, acl.AllowedDirection, fwd4, fwd6, false)
		if acl.AllowedDirection == schema.TrafficDirectionBi {
			appendEgressSiteToSiteRules(rules, acl, schema.TrafficDirectionUni, rev4, rev6, true)
		}
	}
	return rules
}

// AppendEgressPolicyRange appends CIDRs for ACL/firewall from an egress.
// Internet egress stores Range as "*" which is not a CIDR; expand to 0.0.0.0/0
// and ::/0 so internet policies actually install destinations on the exit node.
func AppendEgressPolicyRange(e schema.Egress, rangeStr string, v4, v6 *[]net.IPNet) {
	if IsEgressInternetGateway(e) {
		for _, r := range ExpandEgressRouteRanges(e, true) {
			appendParsedCIDRToFamilies(r, v4, v6)
		}
		return
	}
	if rangeStr == "" {
		return
	}
	appendParsedCIDRToFamilies(rangeStr, v4, v6)
}

func appendParsedCIDRToFamilies(cidrStr string, v4, v6 *[]net.IPNet) {
	ip, cidr, err := net.ParseCIDR(cidrStr)
	if err != nil || cidr == nil {
		return
	}
	if ip.To4() != nil {
		*v4 = append(*v4, *cidr)
	} else {
		*v6 = append(*v6, *cidr)
	}
}

func meshNetsForEgressRouters(egresses []schema.Egress, excludeNodeID string) (ip4 []net.IPNet, ip6 []net.IPNet) {
	seen := make(map[string]struct{})
	for _, eg := range egresses {
		for nodeID := range eg.Nodes {
			if nodeID == excludeNodeID {
				continue
			}
			n, err := getNodeByIDForEgressFw(nodeID)
			if err != nil {
				continue
			}
			if n.Address.IP != nil {
				nw := n.AddressIPNet4()
				key := nw.String()
				if _, ok := seen[key]; !ok {
					seen[key] = struct{}{}
					ip4 = append(ip4, nw)
				}
			}
			if n.Address6.IP != nil {
				nw := n.AddressIPNet6()
				key := nw.String()
				if _, ok := seen[key]; !ok {
					seen[key] = struct{}{}
					ip6 = append(ip6, nw)
				}
			}
		}
	}
	return
}

func GetFwRulesOnIngressGateway(ctx context.Context, node models.Node) (rules []models.FwRule) {
	// fetch user access to static clients via policies
	defer func() {
		sort.Slice(rules, func(i, j int) bool {
			if !rules[i].SrcIP.IP.Equal(rules[j].SrcIP.IP) {
				return string(rules[i].SrcIP.IP.To16()) < string(rules[j].SrcIP.IP.To16())
			}
			return string(rules[i].DstIP.IP.To16()) < string(rules[j].DstIP.IP.To16())
		})
	}()
	defaultDevicePolicy, _ := GetDefaultPolicy(ctx, schema.NetworkID(node.Network), schema.DevicePolicy)
	meshNodes, _ := GetNetworkNodes(ctx, node.Network)
	nodes := append(meshNodes, GetStaticNodesByNetwork(ctx, schema.NetworkID(node.Network), true)...)
	rules = GetFwRulesForUserNodesOnGw(ctx, node, nodes)
	rules = append(rules, GetFwRulesForUserDevicesOnGw(ctx, node, nodes)...)
	// Resolve RelayedNodes ∪ auto-relayed peers once; helpers below must not
	// re-walk GetNodesByIDs / listNetworkNodes for the same set.
	forwarded := nodesForwardedByGateway(ctx, node, meshNodes)
	relayedEgresses := egressesHostedOnNodes(forwarded, node.Network)
	if defaultDevicePolicy.Enabled {
		// AllowAll is only set when All Resources and All Users are both open.
		// With All Users off the ingress chain is DROP, so admin-managed config
		// files still need explicit resource-policy rules. User devices stay on
		// GetFwRulesForUserDevicesOnGw; do not grant them via the mesh range.
		rules = append(rules, getAllResourcesExtClientFwRulesOnGw(nodes)...)
		rules = append(rules, getExtClientEgressFwRulesOnIngressGw(ctx, node)...)
		for _, relayedNode := range forwarded {
			// A relayed/auto-relayed user device is not granted the mesh range by
			// the default device policy; GetFwRulesForUserDevicesOnGw emits its
			// rules from the owner's user policies instead.
			if IsUserOwnedDevice(&relayedNode) {
				continue
			}
			rules = append(rules, meshToPeerOverlayFwRules(node, relayedNode)...)
		}
		if len(relayedEgresses) > 0 {
			// RelayedAllowedIPs / GetAutoRelayPeerIps also advertise egress ranges
			// hosted on forwarded nodes. Overlay ↔ NetworkRange alone is not enough.
			rules = append(rules, getDefaultRelayedEgressFwRulesOnGw(ctx, node, relayedEgresses)...)
		}
		return
	}
	defer func() {
		if len(rules) == 0 && IsNodeAllowedToCommunicateWithAllRsrcs(ctx, node) {
			// These rules have no destination, so netclient allows the source to
			// everything the gateway forwards. Enumerate the resources instead of
			// the mesh range so user devices keep their user-policy restrictions.
			for _, nodeI := range NodesForAllResourcesTag(nodes) {
				src4, src6 := nodeI.AddressIPNet4(), nodeI.AddressIPNet6()
				if nodeI.IsStatic {
					src4, src6 = nodeI.StaticNode.AddressIPNet4(), nodeI.StaticNode.AddressIPNet6()
				}
				if src4.IP != nil {
					rules = append(rules, models.FwRule{
						SrcIP: src4,
						Allow: true,
					})
				}
				if src6.IP != nil {
					rules = append(rules, models.FwRule{
						SrcIP: src6,
						Allow: true,
					})
				}
			}
			return
		}
	}()

	devicePolicies := ListNetworkAccessDevicePolicies(ctx, schema.NetworkID(node.Network))
	prepared := prepareDevicePolicies(ctx, devicePolicies)
	allRsrcsClients := make(map[string]struct{})
	for _, nodeI := range nodes {
		if !nodeI.IsStatic || nodeI.IsUserNode || !nodeI.StaticNode.Enabled {
			continue
		}
		if !nodeAllowedAllRsrcs(prepared, devicePolicies, nodeI) {
			continue
		}
		allRsrcsClients[nodeI.StaticNode.ClientID] = struct{}{}
		rules = appendExtClientBlanketFwRules(rules, node, nodeI)
	}
	// Blanket rules only cover the mesh range. ExtraAllowedIPs sit outside it,
	// and pairwise emission is skipped for these clients, so attach each
	// reachable extclient's egress ranges the same way device policies do.
	rules = appendAllRsrcsClientExtraAllowedIPFwRules(rules, nodes, allRsrcsClients)
	rules = appendStaticPeerFwRules(node, nodes, prepared, allRsrcsClients, rules)

	// For each extclient attached to this gateway, emit explicit allow rules to every
	// egress range it has policy access to (including egresses hosted on other nodes).
	// The peer-iteration above only adds the rule when it happens to iterate the
	// egress-owning peer; that misses orphan/stale egresses and is also brittle when
	// the egress->node ownership map is partial. This pass keys directly off the
	// extclient + egress, which is what netclient needs on the forward chain so
	// EC -> remote_egress traffic isn't dropped at this gateway.
	rules = append(rules, getExtClientEgressFwRulesOnIngressGw(ctx, node)...)
	// Same idea, but for relayed mesh devices: the blanket NetworkRange <-> relayed
	// rule below covers in-mesh traffic; it does not cover traffic from a relayed
	// device to an external egress range (LAN CIDR / VirtualRange / domain CIDRs),
	// so those packets would otherwise be dropped on the relay's forward chain.
	rules = append(rules, getDeviceEgressFwRulesOnIngressGw(ctx, node)...)
	// Inverse of #dev-fwd: when the egress-owning node itself is relayed (or
	// auto-relayed) by this gateway, advertise ACL-allowed mesh → those ranges.
	rules = append(rules, getRelayedEgressFwRulesOnGw(ctx, node, relayedEgresses)...)

	for _, relayedNode := range forwarded {
		if IsUserOwnedDevice(&relayedNode) {
			continue
		}
		rules = append(rules, meshToPeerOverlayFwRules(node, relayedNode)...)
	}
	return
}

// meshToPeerOverlayFwRules emits bidirectional NetworkRange ↔ peer overlay allows
// used on ingress/relay/auto-relay gateways for hairpinned mesh traffic.
func meshToPeerOverlayFwRules(node, peer models.Node) (rules []models.FwRule) {
	if peer.Address.IP != nil && node.NetworkRange.IP != nil {
		rules = append(rules, models.FwRule{
			AllowedProtocol: schema.ALL,
			AllowedPorts:    []string{},
			Allow:           true,
			DstIP:           peer.AddressIPNet4(),
			SrcIP:           node.NetworkRange,
		})
		rules = append(rules, models.FwRule{
			AllowedProtocol: schema.ALL,
			AllowedPorts:    []string{},
			Allow:           true,
			DstIP:           node.NetworkRange,
			SrcIP:           peer.AddressIPNet4(),
		})
	}
	if peer.Address6.IP != nil && node.NetworkRange6.IP != nil {
		rules = append(rules, models.FwRule{
			AllowedProtocol: schema.ALL,
			AllowedPorts:    []string{},
			Allow:           true,
			DstIP:           peer.AddressIPNet6(),
			SrcIP:           node.NetworkRange6,
		})
		rules = append(rules, models.FwRule{
			AllowedProtocol: schema.ALL,
			AllowedPorts:    []string{},
			Allow:           true,
			DstIP:           node.NetworkRange6,
			SrcIP:           peer.AddressIPNet6(),
		})
	}
	return
}

type preparedDevicePolicy struct {
	acl    models.Acl
	src    map[string]struct{}
	dst    map[string]struct{}
	srcAll bool
	dstAll bool
}

func prepareDevicePolicies(ctx context.Context, policies []models.Acl) []preparedDevicePolicy {
	prepared := make([]preparedDevicePolicy, 0, len(policies))
	for _, policy := range policies {
		if !policy.Enabled {
			continue
		}
		src := ConvAclTagToValueMap(policy.Src)
		dst := ConvAclTagToValueMap(policy.Dst)
		for _, dstI := range policy.Dst {
			if dstI.ID != schema.EgressID {
				continue
			}
			e := schema.Egress{ID: dstI.Value}
			if err := e.Get(ctx); err == nil && e.Status {
				for nodeID := range e.Nodes {
					dst[nodeID] = struct{}{}
				}
			}
		}
		_, srcAll := src["*"]
		_, dstAll := dst["*"]
		prepared = append(prepared, preparedDevicePolicy{
			acl: policy, src: src, dst: dst, srcAll: srcAll, dstAll: dstAll,
		})
	}
	return prepared
}

func devicePoliciesAllowAll(policies []preparedDevicePolicy) bool {
	for _, policy := range policies {
		if policy.srcAll && policy.dstAll {
			return true
		}
	}
	return false
}

func nodePolicyKeys(n models.Node) []string {
	keys := make([]string, 0, 4)
	if n.IsStatic {
		if n.StaticNode.ClientID != "" {
			keys = append(keys, n.StaticNode.ClientID)
		}
		for tag := range n.StaticNode.Tags {
			keys = append(keys, tag.String())
		}
	} else {
		keys = append(keys, n.ID.String())
		for tag := range n.Tags {
			keys = append(keys, tag.String())
		}
	}
	if n.IsGw || n.IsIngressGateway {
		keys = append(keys, fmt.Sprintf("%s.%s", n.Network, models.GwTagName))
	}
	return keys
}

// nodeAllowedAllRsrcs mirrors IsNodeAllowedToCommunicateWithAllRsrcs but reads from
// policies that were prepared once by the caller, so an ingress gateway with thousands
// of extclients doesn't re-list and re-convert every policy per client.
func nodeAllowedAllRsrcs(prepared []preparedDevicePolicy, policies []models.Acl, n models.Node) bool {
	target := n
	if n.IsStatic {
		target = models.ConvertToStaticNode(n.StaticNode)
	}
	if CheckIfAnyPolicyisUniDirectional(target, policies) {
		return false
	}
	keys := append(nodePolicyKeys(n), "*")
	for _, policy := range prepared {
		if policy.srcAll && policySideMatch(keys, policy.dst, false) {
			return true
		}
		if policy.dstAll && policySideMatch(keys, policy.src, false) {
			return true
		}
	}
	return false
}

func policySideMatch(keys []string, side map[string]struct{}, all bool) bool {
	if all {
		return true
	}
	for _, key := range keys {
		if _, ok := side[key]; ok {
			return true
		}
	}
	return false
}

func ingressStaticPair(gw models.Node, staticNode, peer models.Node) bool {
	if peer.IsUserNode {
		return false
	}
	if peer.IsStatic && peer.StaticNode.ClientID == staticNode.StaticNode.ClientID {
		return false
	}
	if staticNode.StaticNode.IngressGatewayID != gw.ID.String() &&
		((!peer.IsStatic && peer.ID.String() != gw.ID.String()) ||
			(peer.IsStatic && peer.StaticNode.IngressGatewayID != gw.ID.String())) {
		return false
	}
	return true
}

// appendStaticPeerFwRules pairs extclients with peers using each policy's src and dst
// once. Walking every client against every other client reloads policies per pair and
// stalls pull once a gateway has thousands of extclients.
func appendStaticPeerFwRules(gw models.Node, nodes []models.Node, policies []preparedDevicePolicy, skipClients map[string]struct{}, rules []models.FwRule) []models.FwRule {
	if len(policies) == 0 {
		return rules
	}
	type indexed struct {
		node models.Node
		keys []string
	}
	indexedNodes := make([]indexed, 0, len(nodes))
	for _, n := range nodes {
		if n.IsUserNode {
			continue
		}
		if n.IsStatic && !n.StaticNode.Enabled {
			continue
		}
		indexedNodes = append(indexedNodes, indexed{node: n, keys: nodePolicyKeys(n)})
	}
	seen := make(map[string]struct{})
	for _, policy := range policies {
		var srcs, dsts []indexed
		for _, n := range indexedNodes {
			if policySideMatch(n.keys, policy.src, policy.srcAll) {
				srcs = append(srcs, n)
			}
			if policySideMatch(n.keys, policy.dst, policy.dstAll) {
				dsts = append(dsts, n)
			}
		}
		for _, src := range srcs {
			for _, dst := range dsts {
				staticNode, peer, ok := staticSide(src.node, dst.node)
				if !ok || !ingressStaticPair(gw, staticNode, peer) {
					continue
				}
				if _, ok := skipClients[staticNode.StaticNode.ClientID]; ok {
					continue
				}
				srcKey := policyNodeKey(src.node)
				dstKey := policyNodeKey(dst.node)
				if srcKey == dstKey {
					continue
				}
				// getFwRulesForNodeAndPeerOnGw expands a Bi policy into both legs, so a
				// pair only needs emitting once. Dedupe on the unordered pair rather
				// than skipping the orientation with the larger key: an asymmetric
				// policy such as gateways -> all resources matches each pair in one
				// orientation only, and skipping it drops the pair entirely.
				key := policy.acl.ID + "|" + srcKey + ">" + dstKey
				if policy.acl.AllowedDirection == schema.TrafficDirectionBi {
					lo, hi := srcKey, dstKey
					if lo > hi {
						lo, hi = hi, lo
					}
					key = policy.acl.ID + "|bi|" + lo + "|" + hi
				}
				if _, ok := seen[key]; ok {
					continue
				}
				seen[key] = struct{}{}
				srcNode := src.node
				dstNode := dst.node
				if src.node.IsStatic {
					srcNode = models.ConvertToStaticNode(src.node.StaticNode)
				}
				if dst.node.IsStatic {
					dstNode = models.ConvertToStaticNode(dst.node.StaticNode)
				}
				rules = append(rules, getFwRulesForNodeAndPeerOnGw(srcNode, dstNode, []models.Acl{policy.acl})...)
			}
		}
	}
	return rules
}

func extclientAllowed(policies []preparedDevicePolicy, ec models.ExtClient, peer models.Node, defaultEnabled bool) bool {
	if defaultEnabled || devicePoliciesAllowAll(policies) {
		return true
	}
	static := models.ConvertToStaticNode(ec)
	srcKeys := nodePolicyKeys(static)
	dstKeys := nodePolicyKeys(peer)
	for _, policy := range policies {
		// Egress-routing policies allow the pair when either side routes the
		// policy's egress, same as IsPeerAllowed and IsNodeAllowedToCommunicate.
		if IsEgressRoutingPolicyAllowedForNodes(policy.acl, static, peer) {
			return true
		}
		if policySideMatch(srcKeys, policy.src, policy.srcAll) && policySideMatch(dstKeys, policy.dst, policy.dstAll) {
			return true
		}
		if policy.acl.AllowedDirection == schema.TrafficDirectionBi &&
			policySideMatch(dstKeys, policy.src, policy.srcAll) && policySideMatch(srcKeys, policy.dst, policy.dstAll) {
			return true
		}
	}
	return false
}

func policyNodeKey(n models.Node) string {
	if n.IsStatic {
		return "ec:" + n.StaticNode.ClientID
	}
	return "node:" + n.ID.String()
}

func staticSide(a, b models.Node) (staticNode, peer models.Node, ok bool) {
	if a.IsStatic == b.IsStatic {
		if !a.IsStatic {
			return models.Node{}, models.Node{}, false
		}
		return a, b, true
	}
	if a.IsStatic {
		return a, b, true
	}
	return b, a, true
}

// getAllResourcesExtClientFwRulesOnGw grants enabled admin-managed config files
// the same mesh access All Resources gives other resources. Sources and
// destinations are enumerated overlays (plus ExtraAllowedIPs), never the mesh
// NetworkRange, so host-backed user devices stay on user policies.
func getAllResourcesExtClientFwRulesOnGw(nodes []models.Node) (rules []models.FwRule) {
	var clients, resources []models.Node
	for i := range nodes {
		n := nodes[i]
		if n.IsStatic {
			if n.IsUserNode || !n.StaticNode.Enabled {
				continue
			}
			clients = append(clients, models.ConvertToStaticNode(n.StaticNode))
			continue
		}
		if IsUserOwnedDevice(&n) {
			continue
		}
		resources = append(resources, n)
	}
	if len(clients) == 0 {
		return
	}
	for i := range clients {
		client := clients[i]
		for j := range resources {
			rules = append(rules, biOverlayFwRules(client, resources[j])...)
			rules = append(rules, extraAllowedIPFwRules(client, resources[j])...)
		}
		for j := i + 1; j < len(clients); j++ {
			rules = append(rules, biOverlayFwRules(client, clients[j])...)
			rules = append(rules, extraAllowedIPFwRules(client, clients[j])...)
			rules = append(rules, extraAllowedIPFwRules(clients[j], client)...)
		}
	}
	return
}

func overlayFwAddr4(n models.Node) net.IPNet {
	if n.IsStatic && n.StaticNode.Address != "" {
		return n.StaticNode.AddressIPNet4()
	}
	if n.Address.IP != nil {
		return n.AddressIPNet4()
	}
	return net.IPNet{}
}

func overlayFwAddr6(n models.Node) net.IPNet {
	if n.IsStatic && n.StaticNode.Address6 != "" {
		return n.StaticNode.AddressIPNet6()
	}
	if n.Address6.IP != nil {
		return n.AddressIPNet6()
	}
	return net.IPNet{}
}

func biOverlayFwRules(a, b models.Node) (rules []models.FwRule) {
	a4, b4 := overlayFwAddr4(a), overlayFwAddr4(b)
	if a4.IP != nil && b4.IP != nil {
		rules = append(rules,
			models.FwRule{SrcIP: a4, DstIP: b4, AllowedProtocol: schema.ALL, Allow: true},
			models.FwRule{SrcIP: b4, DstIP: a4, AllowedProtocol: schema.ALL, Allow: true},
		)
	}
	a6, b6 := overlayFwAddr6(a), overlayFwAddr6(b)
	if a6.IP != nil && b6.IP != nil {
		rules = append(rules,
			models.FwRule{SrcIP: a6, DstIP: b6, AllowedProtocol: schema.ALL, Allow: true},
			models.FwRule{SrcIP: b6, DstIP: a6, AllowedProtocol: schema.ALL, Allow: true},
		)
	}
	return
}

// appendAllRsrcsClientExtraAllowedIPFwRules grants ExtraAllowedIPs whenever a
// config file is allowed to all resources. Overlay access is not enough: those
// CIDRs are outside the mesh range, and skipClients keeps pairwise rules from
// emitting them.
func appendAllRsrcsClientExtraAllowedIPFwRules(rules []models.FwRule, nodes []models.Node, allRsrcsClients map[string]struct{}) []models.FwRule {
	if len(allRsrcsClients) == 0 {
		return rules
	}
	var clients, sources []models.Node
	for i := range nodes {
		n := nodes[i]
		if n.IsStatic {
			if n.IsUserNode || !n.StaticNode.Enabled {
				continue
			}
			client := models.ConvertToStaticNode(n.StaticNode)
			clients = append(clients, client)
			sources = append(sources, client)
			continue
		}
		if IsUserOwnedDevice(&n) {
			continue
		}
		sources = append(sources, n)
	}
	for _, client := range clients {
		if _, ok := allRsrcsClients[client.StaticNode.ClientID]; !ok {
			continue
		}
		for _, src := range sources {
			if src.IsStatic && src.StaticNode.ClientID == client.StaticNode.ClientID {
				continue
			}
			rules = append(rules, extraAllowedIPFwRules(client, src)...)
		}
		for _, peer := range clients {
			if peer.StaticNode.ClientID == client.StaticNode.ClientID {
				continue
			}
			rules = append(rules, extraAllowedIPFwRules(peer, client)...)
		}
	}
	return rules
}

// extraAllowedIPFwRules allows peer overlay addresses to reach CIDRs behind client.
func extraAllowedIPFwRules(client, peer models.Node) (rules []models.FwRule) {
	if len(client.StaticNode.ExtraAllowedIPs) == 0 {
		return
	}
	peer4, peer6 := overlayFwAddr4(peer), overlayFwAddr6(peer)
	for _, additionalAllowedIPNet := range client.StaticNode.ExtraAllowedIPs {
		_, ipNet, err := net.ParseCIDR(additionalAllowedIPNet)
		if err != nil {
			continue
		}
		if ipNet.IP.To4() != nil && peer4.IP != nil {
			rules = append(rules, models.FwRule{SrcIP: peer4, DstIP: *ipNet, AllowedProtocol: schema.ALL, Allow: true})
		} else if ipNet.IP.To4() == nil && peer6.IP != nil {
			rules = append(rules, models.FwRule{SrcIP: peer6, DstIP: *ipNet, AllowedProtocol: schema.ALL, Allow: true})
		}
	}
	return
}

// IndexNonRACExtClientInTagMap adds an admin-managed config file to the resource
// tag map. All Resources ("*") includes the client even when it has no tags.
// RAC clients stay out; user policies cover those.
func IndexNonRACExtClientInTagMap(tagNodesMap map[models.TagID][]models.Node, extclient models.ExtClient) {
	if tagNodesMap == nil || extclient.RemoteAccessClientID != "" {
		return
	}
	static := models.ConvertToStaticNode(extclient)
	tagNodesMap[models.TagID(extclient.ClientID)] = []models.Node{
		{
			IsStatic:   true,
			StaticNode: extclient,
		},
	}
	tagNodesMap["*"] = append(tagNodesMap["*"], static)
	if extclient.Mutex != nil {
		extclient.Mutex.Lock()
		defer extclient.Mutex.Unlock()
	}
	for tagID := range extclient.Tags {
		if tagID == models.TagID(extclient.ClientID) {
			continue
		}
		tagNodesMap[tagID] = append(tagNodesMap[tagID], models.ConvertToStaticNode(extclient))
	}
}

func appendExtClientBlanketFwRules(rules []models.FwRule, gw, nodeI models.Node) []models.FwRule {
	if nodeI.Address.IP != nil && gw.NetworkRange.IP != nil {
		client := net.IPNet{IP: nodeI.Address.IP, Mask: net.CIDRMask(32, 32)}
		rules = append(rules,
			models.FwRule{SrcIP: client, DstIP: gw.NetworkRange, AllowedProtocol: schema.ALL, Allow: true},
			models.FwRule{SrcIP: gw.NetworkRange, DstIP: client, AllowedProtocol: schema.ALL, Allow: true},
		)
	}
	if nodeI.Address6.IP != nil && gw.NetworkRange6.IP != nil {
		client := net.IPNet{IP: nodeI.Address6.IP, Mask: net.CIDRMask(128, 128)}
		rules = append(rules,
			models.FwRule{SrcIP: client, DstIP: gw.NetworkRange6, AllowedProtocol: schema.ALL, Allow: true},
			models.FwRule{SrcIP: gw.NetworkRange6, DstIP: client, AllowedProtocol: schema.ALL, Allow: true},
		)
	}
	return rules
}

func getFwRulesForNodeAndPeerOnGw(node, peer models.Node, allowedPolicies []models.Acl) (rules []models.FwRule) {

	for _, policy := range allowedPolicies {
		// if static peer dst rule not for ingress node -> skip
		if node.Address.IP != nil && peer.Address.IP != nil {
			rules = append(rules, models.FwRule{
				SrcIP: net.IPNet{
					IP:   node.Address.IP,
					Mask: net.CIDRMask(32, 32),
				},
				DstIP: net.IPNet{
					IP:   peer.Address.IP,
					Mask: net.CIDRMask(32, 32),
				},
				AllowedProtocol: schema.ALL,
				Allow:           true,
			})
		}

		if node.Address6.IP != nil && peer.Address6.IP != nil {
			rules = append(rules, models.FwRule{
				SrcIP: net.IPNet{
					IP:   node.Address6.IP,
					Mask: net.CIDRMask(128, 128),
				},
				DstIP: net.IPNet{
					IP:   peer.Address6.IP,
					Mask: net.CIDRMask(128, 128),
				},
				Allow: true,
			})
		}
		if policy.AllowedDirection == schema.TrafficDirectionBi {
			if node.Address.IP != nil && peer.Address.IP != nil {
				rules = append(rules, models.FwRule{
					SrcIP: net.IPNet{
						IP:   peer.Address.IP,
						Mask: net.CIDRMask(32, 32),
					},
					DstIP: net.IPNet{
						IP:   node.Address.IP,
						Mask: net.CIDRMask(32, 32),
					},
					Allow: true,
				})
			}

			if node.Address6.IP != nil && peer.Address6.IP != nil {
				rules = append(rules, models.FwRule{
					SrcIP: net.IPNet{
						IP:   peer.Address6.IP,
						Mask: net.CIDRMask(128, 128),
					},
					DstIP: net.IPNet{
						IP:   node.Address6.IP,
						Mask: net.CIDRMask(128, 128),
					},
					Allow: true,
				})
			}
		}
		if len(node.StaticNode.ExtraAllowedIPs) > 0 {
			for _, additionalAllowedIPNet := range node.StaticNode.ExtraAllowedIPs {
				_, ipNet, err := net.ParseCIDR(additionalAllowedIPNet)
				if err != nil {
					continue
				}
				if ipNet.IP.To4() != nil && peer.Address.IP != nil {
					rules = append(rules, models.FwRule{
						SrcIP: net.IPNet{
							IP:   peer.Address.IP,
							Mask: net.CIDRMask(32, 32),
						},
						DstIP:           *ipNet,
						AllowedProtocol: schema.ALL,
						Allow:           true,
					})
				} else if peer.Address6.IP != nil {
					rules = append(rules, models.FwRule{
						SrcIP: net.IPNet{
							IP:   peer.Address6.IP,
							Mask: net.CIDRMask(128, 128),
						},
						DstIP:           *ipNet,
						AllowedProtocol: schema.ALL,
						Allow:           true,
					})
				}

			}

		}
		if len(peer.StaticNode.ExtraAllowedIPs) > 0 {
			for _, additionalAllowedIPNet := range peer.StaticNode.ExtraAllowedIPs {
				_, ipNet, err := net.ParseCIDR(additionalAllowedIPNet)
				if err != nil {
					continue
				}
				if ipNet.IP.To4() != nil && node.Address.IP != nil {
					rules = append(rules, models.FwRule{
						SrcIP: net.IPNet{
							IP:   node.Address.IP,
							Mask: net.CIDRMask(32, 32),
						},
						DstIP:           *ipNet,
						AllowedProtocol: schema.ALL,
						Allow:           true,
					})
				} else if node.Address6.IP != nil {
					rules = append(rules, models.FwRule{
						SrcIP: net.IPNet{
							IP:   node.Address6.IP,
							Mask: net.CIDRMask(128, 128),
						},
						DstIP:           *ipNet,
						AllowedProtocol: schema.ALL,
						Allow:           true,
					})
				}

			}

		}

		// add egress range rules
		selectedIP4, selectedIP6 := getSelectedEgressIPNets(policy.Dst)
		for _, dstI := range policy.Dst {
			if dstI.ID == schema.EgressID {

				e := schema.Egress{ID: dstI.Value}
				err := e.Get(db.WithContext(context.TODO()))
				if err != nil {
					continue
				}
				nodeOwnsEgress := false
				if _, ok := e.Nodes[node.ID.String()]; ok {
					nodeOwnsEgress = true
				}
				if HasEgressDomainAns(e) {
					if len(selectedIP4) > 0 || len(selectedIP6) > 0 {
						for _, cidr := range selectedIP4 {
							if node.Address.IP != nil {
								rules = append(rules, models.FwRule{
									SrcIP: net.IPNet{
										IP:   node.Address.IP,
										Mask: net.CIDRMask(32, 32),
									},
									DstIP:           cidr,
									AllowedProtocol: policy.Proto,
									AllowedPorts:    policy.Port,
									Allow:           true,
								})
							}
						}
						for _, cidr := range selectedIP6 {
							if node.Address6.IP != nil {
								rules = append(rules, models.FwRule{
									SrcIP: net.IPNet{
										IP:   node.Address6.IP,
										Mask: net.CIDRMask(128, 128),
									},
									DstIP:           cidr,
									AllowedProtocol: policy.Proto,
									AllowedPorts:    policy.Port,
									Allow:           true,
								})
							}
						}
						continue
					}
					for _, domainAnsI := range AllDomainAnsFromEgress(e) {
						dstI.Value = domainAnsI

						ip, cidr, err := net.ParseCIDR(dstI.Value)
						if err == nil {
							if ip.To4() != nil {
								if node.Address.IP != nil {
									rules = append(rules, models.FwRule{
										SrcIP: net.IPNet{
											IP:   node.Address.IP,
											Mask: net.CIDRMask(32, 32),
										},
										DstIP: *cidr,
										Allow: true,
									})
								}
							} else {
								if node.Address6.IP != nil {
									rules = append(rules, models.FwRule{
										SrcIP: net.IPNet{
											IP:   node.Address6.IP,
											Mask: net.CIDRMask(128, 128),
										},
										DstIP: *cidr,
										Allow: true,
									})
								}
							}

						}
					}
				} else {
					if len(selectedIP4) > 0 || len(selectedIP6) > 0 {
						for _, cidr := range selectedIP4 {
							if node.Address.IP != nil {
								rules = append(rules, models.FwRule{
									SrcIP: net.IPNet{
										IP:   node.Address.IP,
										Mask: net.CIDRMask(32, 32),
									},
									DstIP:           cidr,
									AllowedProtocol: policy.Proto,
									AllowedPorts:    policy.Port,
									Allow:           true,
								})
							}
						}
						for _, cidr := range selectedIP6 {
							if node.Address6.IP != nil {
								rules = append(rules, models.FwRule{
									SrcIP: net.IPNet{
										IP:   node.Address6.IP,
										Mask: net.CIDRMask(128, 128),
									},
									DstIP:           cidr,
									AllowedProtocol: policy.Proto,
									AllowedPorts:    policy.Port,
									Allow:           true,
								})
							}
						}
						continue
					}
					// Use virtual range if node doesn't own the egress, otherwise use regular range
					egressRange := e.Range
					if !nodeOwnsEgress && e.VirtualRange != "" {
						egressRange = e.VirtualRange
					}
					if egressRange != "" {
						dstI.Value = egressRange

						ip, cidr, err := net.ParseCIDR(dstI.Value)
						if err == nil {
							if ip.To4() != nil {
								if node.Address.IP != nil {
									rules = append(rules, models.FwRule{
										SrcIP: net.IPNet{
											IP:   node.Address.IP,
											Mask: net.CIDRMask(32, 32),
										},
										DstIP: *cidr,
										Allow: true,
									})
								}
							} else {
								if node.Address6.IP != nil {
									rules = append(rules, models.FwRule{
										SrcIP: net.IPNet{
											IP:   node.Address6.IP,
											Mask: net.CIDRMask(128, 128),
										},
										DstIP: *cidr,
										Allow: true,
									})
								}
							}

						}
					}
				}

			}
		}
	}

	return
}

var CleanupGwsMigration = func(ctx context.Context) {}

var CheckIfAnyPolicyisUniDirectional = func(targetNode models.Node, acls []models.Acl) bool {
	return false
}

func GetAclRulesForNode(ctx context.Context, g *PeerGraph, targetnodeI *models.Node, networkNodes []models.Node) (rules map[string]models.AclRule) {
	targetnode := *targetnodeI
	if networkNodes == nil && g != nil {
		networkNodes = g.NetworkNodes(targetnode.Network)
	}
	defer func() {
		//if !targetnode.IsIngressGateway {
		rules = GetUserAclRulesForNode(ctx, &targetnode, rules)
		//}
		rules = GetUserDeviceAclRulesForNode(ctx, g, &targetnode, networkNodes, rules)
	}()
	rules = make(map[string]models.AclRule)
	if IsNodeAllowedToCommunicateWithAllRsrcs(ctx, targetnode) {
		aclRule := models.AclRule{
			ID:              fmt.Sprintf("%s-all-allowed-node-rule", targetnode.ID.String()),
			AllowedProtocol: schema.ALL,
			Direction:       schema.TrafficDirectionBi,
			Allowed:         true,
			Dst:             []net.IPNet{targetnode.AddressIPNet4()},
			Dst6:            []net.IPNet{targetnode.AddressIPNet6()},
		}
		// Enumerate the resources rather than using the mesh range: this rule's
		// destination includes the egress ranges this node owns, so the range
		// would hand user devices those ranges outside their user policies.
		appendNodeIPsToAclRule(&aclRule, GetTagMapWithNetworkNodes(ctx, schema.NetworkID(targetnode.Network), g.NetworkNodes(targetnode.Network), true)["*"], targetnode.ID.String())
		aclRule.IPList = UniqueIPNetList(aclRule.IPList)
		aclRule.IP6List = UniqueIPNetList(aclRule.IP6List)
		e := schema.Egress{Network: targetnode.Network}
		egressRanges4 := []net.IPNet{}
		egressRanges6 := []net.IPNet{}
		eli, _ := e.ListByNetwork(ctx)
		for _, eI := range eli {
			if !eI.Status || len(eI.Nodes) == 0 {
				continue
			}
			if _, ok := eI.Nodes[targetnode.ID.String()]; ok {
				AppendEgressPolicyRange(eI, eI.Range, &egressRanges4, &egressRanges6)
			}
		}
		if len(egressRanges4) > 0 {
			aclRule.Dst = append(aclRule.Dst, egressRanges4...)
		}
		if len(egressRanges6) > 0 {
			aclRule.Dst6 = append(aclRule.Dst6, egressRanges6...)
		}
		// Auto-relay: hairpinned peer overlays must also be allowed on ACL-IN.
		for _, peer := range nodesAutoRelayedVia(ctx, targetnode, networkNodes) {
			if IsUserOwnedDevice(&peer) {
				continue
			}
			if peer.Address.IP != nil {
				aclRule.Dst = append(aclRule.Dst, peer.AddressIPNet4())
			}
			if peer.Address6.IP != nil {
				aclRule.Dst6 = append(aclRule.Dst6, peer.AddressIPNet6())
			}
		}
		aclRule.Dst = UniqueIPNetList(aclRule.Dst)
		aclRule.Dst6 = UniqueIPNetList(aclRule.Dst6)
		rules[aclRule.ID] = aclRule
		// The rule above allows everything, so a targeting policy needs its own
		// rule for the site addresses, scoped to its proto and ports.
		var nodeTags map[models.TagID]struct{}
		if targetnode.Mutex != nil {
			targetnode.Mutex.Lock()
			nodeTags = maps.Clone(targetnode.Tags)
			targetnode.Mutex.Unlock()
		} else {
			nodeTags = maps.Clone(targetnode.Tags)
		}
		if nodeTags == nil {
			nodeTags = make(map[models.TagID]struct{})
		}
		nodeTags[models.TagID(targetnode.ID.String())] = struct{}{}
		nodeTags["*"] = struct{}{}
		for _, acl := range getNetworkAccessDevicePolicies(ctx, schema.NetworkID(targetnode.Network)) {
			if !acl.Enabled || !aclTagsMatchNode(acl.Dst, nodeTags) {
				continue
			}
			ip4, ip6 := srcEgressSiteNets(acl.Src)
			rule := models.AclRule{ID: acl.ID + srcEgressInputSuffix, AllowedProtocol: acl.Proto, AllowedPorts: acl.Port, Allowed: true}
			// Only the families the node has: a missing one would leave a nil
			// destination behind, which the peer reads as any address.
			if targetnode.Address.IP != nil {
				rule.IPList, rule.Dst = UniqueIPNetList(ip4), []net.IPNet{targetnode.AddressIPNet4()}
			}
			if targetnode.Address6.IP != nil {
				rule.IP6List, rule.Dst6 = UniqueIPNetList(ip6), []net.IPNet{targetnode.AddressIPNet6()}
			}
			if len(rule.IPList) > 0 || len(rule.IP6List) > 0 {
				rules[rule.ID] = rule
			}
		}
		return
	}
	var taggedNodes map[models.TagID][]models.Node
	if targetnode.IsIngressGateway {
		taggedNodes = GetTagMapWithNetworkNodes(ctx, schema.NetworkID(targetnode.Network), networkNodes, false)
	} else {
		taggedNodes = GetTagMapWithNetworkNodes(ctx, schema.NetworkID(targetnode.Network), networkNodes, true)
	}
	acls := getNetworkAccessDevicePolicies(ctx, schema.NetworkID(targetnode.Network))
	var targetNodeTags = make(map[models.TagID]struct{})
	if targetnode.Mutex != nil {
		targetnode.Mutex.Lock()
		targetNodeTags = maps.Clone(targetnode.Tags)
		targetnode.Mutex.Unlock()
	} else {
		targetNodeTags = maps.Clone(targetnode.Tags)
	}
	if targetNodeTags == nil {
		targetNodeTags = make(map[models.TagID]struct{})
	}
	targetNodeTags[models.TagID(targetnode.ID.String())] = struct{}{}
	targetNodeTags["*"] = struct{}{}
	for _, acl := range acls {
		if !acl.Enabled {
			continue
		}
		srcTags := ConvAclTagToValueMap(acl.Src)
		dstTags := ConvAclTagToValueMap(acl.Dst)
		// Expand any EgressID entries on the src side into the egress's owner
		// node IDs. ConvAclTagToValueMap collapses every tag to its raw Value,
		// so an "EgressID:blr-eg" entry only ends up in srcTags as the literal
		// "blr-eg" key, which never matches any node in taggedNodes/GetNodeByID
		// below. As a result, a site-to-site policy whose src is "an egress"
		// (rather than a node-tag/node-id) would emit a rule on the dst-side
		// egress node with no entries from the src-egress mesh routers in the
		// IPList - so the dst node's INPUT chain would silently drop incoming
		// wg traffic from the src-egress router and the handshake/connection
		// would never establish. Inserting the egress's owner node IDs into
		// srcTags lets the existing taggedNodes[NodeID] / GetNodeByID(NodeID)
		// resolution add their mesh AddressIPNet4/6 to the rule's IPList.
		for _, src := range acl.Src {
			if src.ID != schema.EgressID {
				continue
			}
			e, err := getEgressByID(src.Value)
			if err == nil && e.Status {
				for nodeID := range e.Nodes {
					srcTags[nodeID] = struct{}{}
				}
			}
		}
		egressRanges4 := []net.IPNet{}
		egressRanges6 := []net.IPNet{}
		selectedIP4, selectedIP6 := getSelectedEgressIPNets(acl.Dst)
		for _, dst := range acl.Dst {
			if dst.Value == "*" {
				e := schema.Egress{Network: targetnode.Network}
				eli, _ := e.ListByNetwork(ctx)
				for _, eI := range eli {
					if !eI.Status || len(eI.Nodes) == 0 {
						continue
					}
					nodeOwnsEgress := false
					if _, ok := eI.Nodes[targetnode.ID.String()]; ok {
						nodeOwnsEgress = true
						dstTags[targetnode.ID.String()] = struct{}{}
					}
					if nodeOwnsEgress {
						if len(selectedIP4) > 0 || len(selectedIP6) > 0 {
							egressRanges4 = append(egressRanges4, selectedIP4...)
							egressRanges6 = append(egressRanges6, selectedIP6...)
						} else if servercfg.IsPro && IsDomainBasedEgress(eI) && HasEgressDomainAns(eI) {
							for _, domainAnsI := range AllDomainAnsFromEgress(eI) {
								ip, cidr, err := net.ParseCIDR(domainAnsI)
								if err == nil {
									if ip.To4() != nil {
										egressRanges4 = append(egressRanges4, *cidr)
									} else {
										egressRanges6 = append(egressRanges6, *cidr)
									}
								}
							}
						} else {
							AppendEgressPolicyRange(eI, eI.Range, &egressRanges4, &egressRanges6)
						}
					} else if eI.VirtualRange != "" {
						// Use virtual range if target node doesn't own the egress
						_, cidr, err := net.ParseCIDR(eI.VirtualRange)
						if err == nil {
							if cidr.IP.To4() != nil {
								egressRanges4 = append(egressRanges4, *cidr)
							} else {
								egressRanges6 = append(egressRanges6, *cidr)
							}
						}
					}
				}
				break
			}
			if dst.ID == schema.EgressID {
				e, err := getEgressByID(dst.Value)
				if err == nil && e.Status && len(e.Nodes) > 0 {
					nodeOwnsEgress := false
					if _, ok := e.Nodes[targetnode.ID.String()]; ok {
						nodeOwnsEgress = true
						dstTags[targetnode.ID.String()] = struct{}{}
					}
					if nodeOwnsEgress {
						if len(selectedIP4) > 0 || len(selectedIP6) > 0 {
							egressRanges4 = append(egressRanges4, selectedIP4...)
							egressRanges6 = append(egressRanges6, selectedIP6...)
						} else if servercfg.IsPro && IsDomainBasedEgress(e) && HasEgressDomainAns(e) {
							for _, domainAnsI := range AllDomainAnsFromEgress(e) {
								ip, cidr, err := net.ParseCIDR(domainAnsI)
								if err == nil {
									if ip.To4() != nil {
										egressRanges4 = append(egressRanges4, *cidr)
									} else {
										egressRanges6 = append(egressRanges6, *cidr)
									}
								}
							}
						} else {
							AppendEgressPolicyRange(e, e.Range, &egressRanges4, &egressRanges6)
						}
					} else if e.VirtualRange != "" {
						// Use virtual range if target node doesn't own the egress
						_, cidr, err := net.ParseCIDR(e.VirtualRange)
						if err == nil {
							if cidr.IP.To4() != nil {
								egressRanges4 = append(egressRanges4, *cidr)
							} else {
								egressRanges6 = append(egressRanges6, *cidr)
							}
						}
					}

				}
			}

		}
		_, srcAll := srcTags["*"]
		_, dstAll := dstTags["*"]
		aclRule := models.AclRule{
			ID:              acl.ID,
			AllowedProtocol: acl.Proto,
			AllowedPorts:    acl.Port,
			Direction:       acl.AllowedDirection,
			Allowed:         true,
			Dst:             []net.IPNet{targetnode.AddressIPNet4()},
			Dst6:            []net.IPNet{targetnode.AddressIPNet6()},
		}
		if len(egressRanges4) > 0 {
			aclRule.Dst = append(aclRule.Dst, egressRanges4...)
		}
		if len(egressRanges6) > 0 {
			aclRule.Dst6 = append(aclRule.Dst6, egressRanges6...)
		}
		for nodeTag := range targetNodeTags {
			if acl.AllowedDirection == schema.TrafficDirectionBi {
				var existsInSrcTag bool
				var existsInDstTag bool

				if _, ok := srcTags[nodeTag.String()]; ok || srcAll {
					existsInSrcTag = true
				}
				if _, ok := srcTags[targetnode.ID.String()]; ok || srcAll {
					existsInSrcTag = true
				}
				if _, ok := dstTags[nodeTag.String()]; ok || dstAll {
					existsInDstTag = true
				}
				if _, ok := dstTags[targetnode.ID.String()]; ok || dstAll {
					existsInDstTag = true
				}

				if existsInSrcTag /* && !existsInDstTag*/ {
					// get all dst tags
					for dst := range dstTags {
						if dst == nodeTag.String() {
							continue
						}
						// Get peers in the tags and add allowed rules
						nodes := taggedNodes[models.TagID(dst)]
						if dst != targetnode.ID.String() {
							node, err := GetNodeByID(dst)
							if err == nil {
								nodes = append(nodes, node)
							}
						}

						for _, node := range nodes {
							if node.ID == targetnode.ID {
								continue
							}
							if node.IsStatic && node.StaticNode.IngressGatewayID == targetnode.ID.String() {
								continue
							}
							if node.Address.IP != nil {
								aclRule.IPList = append(aclRule.IPList, node.AddressIPNet4())
							}
							if node.Address6.IP != nil {
								aclRule.IP6List = append(aclRule.IP6List, node.AddressIPNet6())
							}
							if node.IsStatic && node.StaticNode.Address != "" {
								aclRule.IPList = append(aclRule.IPList, node.StaticNode.AddressIPNet4())
							}
							if node.IsStatic && node.StaticNode.Address6 != "" {
								aclRule.IP6List = append(aclRule.IP6List, node.StaticNode.AddressIPNet6())
							}
						}
					}
				}
				if existsInDstTag /*&& !existsInSrcTag*/ {
					// get all src tags
					for src := range srcTags {
						if src == nodeTag.String() {
							continue
						}
						// Get peers in the tags and add allowed rules
						nodes := taggedNodes[models.TagID(src)]
						if src != targetnode.ID.String() {
							node, err := GetNodeByID(src)
							if err == nil {
								nodes = append(nodes, node)
							}
						}
						for _, node := range nodes {
							if node.ID == targetnode.ID {
								continue
							}
							if node.IsStatic && node.StaticNode.IngressGatewayID == targetnode.ID.String() {
								continue
							}
							if node.Address.IP != nil {
								aclRule.IPList = append(aclRule.IPList, node.AddressIPNet4())
							}
							if node.Address6.IP != nil {
								aclRule.IP6List = append(aclRule.IP6List, node.AddressIPNet6())
							}
							if node.IsStatic && node.StaticNode.Address != "" {
								aclRule.IPList = append(aclRule.IPList, node.StaticNode.AddressIPNet4())
							}
							if node.IsStatic && node.StaticNode.Address6 != "" {
								aclRule.IP6List = append(aclRule.IP6List, node.StaticNode.AddressIPNet6())
							}
						}
					}
				}
			} else {
				_, all := dstTags["*"]
				if _, ok := dstTags[nodeTag.String()]; ok || all {
					// get all src tags
					for src := range srcTags {
						if src == nodeTag.String() {
							continue
						}
						// Get peers in the tags and add allowed rules
						nodes := taggedNodes[models.TagID(src)]
						for _, node := range nodes {
							if node.ID == targetnode.ID {
								continue
							}
							if node.IsStatic && node.StaticNode.IngressGatewayID == targetnode.ID.String() {
								continue
							}
							if node.Address.IP != nil {
								aclRule.IPList = append(aclRule.IPList, node.AddressIPNet4())
							}
							if node.Address6.IP != nil {
								aclRule.IP6List = append(aclRule.IP6List, node.AddressIPNet6())
							}
							if node.IsStatic && node.StaticNode.Address != "" {
								aclRule.IPList = append(aclRule.IPList, node.StaticNode.AddressIPNet4())
							}
							if node.IsStatic && node.StaticNode.Address6 != "" {
								aclRule.IP6List = append(aclRule.IP6List, node.StaticNode.AddressIPNet6())
							}
						}
					}
				}
			}

		}

		if len(aclRule.IPList) > 0 || len(aclRule.IP6List) > 0 {
			aclRule.IPList = UniqueIPNetList(aclRule.IPList)
			aclRule.IP6List = UniqueIPNetList(aclRule.IP6List)
			rules[acl.ID] = aclRule
		}
	}
	// Auto-relay GWs hairpin ACL-allowed traffic between peers that removed each
	// other as direct WG peers. Also emit ACL-IN rules with Dst = auto-relayed
	// peer overlays so those packets are not dropped on the gateway.
	for aclID, aclRule := range appendAutoRelayPeerAclRules(ctx, targetnode, acls, taggedNodes, networkNodes) {
		rules[aclID] = aclRule
	}
	return rules
}

// GetEgressDefaultAllowAllFwRule returns one bidirectional allow from the node's VPN (mesh) CIDR(s)
// to every egress LAN range this gateway advertises, for default all-resources device+user policies.
// Netclients use this to install a single mesh → LAN ACCEPT (e.g. 100.64.0.0/16 → 10.104.0.0/20).
func GetEgressDefaultAllowAllFwRule(node models.Node) (models.AclRule, bool) {
	if !node.EgressDetails.IsEgressGateway || len(node.EgressDetails.EgressGatewayRequest.Ranges) == 0 {
		return models.AclRule{}, false
	}
	if node.NetworkRange.IP == nil && node.NetworkRange6.IP == nil {
		return models.AclRule{}, false
	}
	var dst4, dst6 []net.IPNet
	for _, r := range node.EgressDetails.EgressGatewayRequest.Ranges {
		_, cidr, err := net.ParseCIDR(r)
		if err != nil {
			continue
		}
		if cidr.IP.To4() != nil {
			dst4 = append(dst4, *cidr)
		} else {
			dst6 = append(dst6, *cidr)
		}
	}
	if len(dst4) == 0 && len(dst6) == 0 {
		return models.AclRule{}, false
	}
	rule := models.AclRule{
		ID:              fmt.Sprintf("%s-egress-all-rsrc-mesh", node.ID.String()),
		AllowedProtocol: schema.ALL,
		Direction:       schema.TrafficDirectionBi,
		Allowed:         true,
	}
	if node.NetworkRange.IP != nil {
		rule.IPList = []net.IPNet{node.NetworkRange}
	}
	if node.NetworkRange6.IP != nil {
		rule.IP6List = []net.IPNet{node.NetworkRange6}
	}
	if len(dst4) > 0 {
		rule.Dst = UniqueIPNetList(dst4)
	}
	if len(dst6) > 0 {
		rule.Dst6 = UniqueIPNetList(dst6)
	}
	return rule, true
}

type egressIPPair struct {
	src, dst net.IPNet
	anyDst   bool
}

func aclRuleScopeKey(r models.AclRule) string {
	ports := append([]string(nil), r.AllowedPorts...)
	sort.Strings(ports)
	return fmt.Sprintf("%s|%s|%d", r.AllowedProtocol, strings.Join(ports, ","), r.Direction)
}

func collectNewEgressPairs(srcs, dsts []net.IPNet, prefix string, seen map[string]struct{}) []egressIPPair {
	if len(srcs) == 0 {
		return nil
	}
	anyDst := len(dsts) == 0
	dstUse := dsts
	if anyDst {
		dstUse = []net.IPNet{{}}
	}
	kept := make([]egressIPPair, 0, len(srcs)*len(dstUse))
	for _, src := range srcs {
		for _, dst := range dstUse {
			dstKey := "*"
			if !anyDst {
				dstKey = dst.String()
			}
			key := prefix + src.String() + ">" + dstKey
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			kept = append(kept, egressIPPair{src: src, dst: dst, anyDst: anyDst})
		}
	}
	return kept
}

// rectangularEgressPairs reports whether pairs are a full src × dst product.
// An empty pair list is a rectangle with no addresses. A hole (one source
// missing a destination another source still has) is not.
func rectangularEgressPairs(pairs []egressIPPair) (srcs, dsts []net.IPNet, ok bool) {
	if len(pairs) == 0 {
		return nil, nil, true
	}
	srcSet := make(map[string]net.IPNet)
	dstSet := make(map[string]net.IPNet)
	perSrc := make(map[string]int)
	anyDst := pairs[0].anyDst
	for _, p := range pairs {
		if p.anyDst != anyDst {
			return nil, nil, false
		}
		srcSet[p.src.String()] = p.src
		if anyDst {
			dstSet["*"] = net.IPNet{}
		} else {
			dstSet[p.dst.String()] = p.dst
		}
		perSrc[p.src.String()]++
	}
	nDst := len(dstSet)
	if len(pairs) != len(srcSet)*nDst {
		return nil, nil, false
	}
	for _, n := range perSrc {
		if n != nDst {
			return nil, nil, false
		}
	}
	srcs = make([]net.IPNet, 0, len(srcSet))
	for _, n := range srcSet {
		srcs = append(srcs, n)
	}
	sortIPNets(srcs)
	if anyDst {
		return srcs, nil, true
	}
	dsts = make([]net.IPNet, 0, len(dstSet))
	for _, n := range dstSet {
		dsts = append(dsts, n)
	}
	sortIPNets(dsts)
	return srcs, dsts, true
}

func egressPairsBySrc(pairs []egressIPPair) []egressIPPairGroup {
	order := make([]string, 0)
	groups := make(map[string]*egressIPPairGroup)
	for _, p := range pairs {
		k := p.src.String()
		g, ok := groups[k]
		if !ok {
			g = &egressIPPairGroup{src: p.src, anyDst: p.anyDst}
			groups[k] = g
			order = append(order, k)
		}
		if !p.anyDst {
			g.dsts = append(g.dsts, p.dst)
		}
	}
	out := make([]egressIPPairGroup, 0, len(order))
	for _, k := range order {
		g := groups[k]
		sortIPNets(g.dsts)
		out = append(out, *g)
	}
	return out
}

type egressIPPairGroup struct {
	src    net.IPNet
	dsts   []net.IPNet
	anyDst bool
}

// dedupeEgressAclRules drops (src, dst, proto, ports, direction) tuples that
// an earlier rule already covers. The client expands each rule as IPList × Dst,
// so overlapping policies otherwise install the same iptables ACCEPT twice.
// A reversed tuple is a different pair and is kept.
func dedupeEgressAclRules(in map[string]models.AclRule) map[string]models.AclRule {
	if len(in) < 2 {
		return in
	}
	ids := make([]string, 0, len(in))
	for id := range in {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	seen := make(map[string]struct{})
	out := make(map[string]models.AclRule, len(in))
	for _, id := range ids {
		rule := in[id]
		scope := aclRuleScopeKey(rule)
		v4 := collectNewEgressPairs(rule.IPList, rule.Dst, scope+"|4|", seen)
		v6 := collectNewEgressPairs(rule.IP6List, rule.Dst6, scope+"|6|", seen)
		if len(v4) == 0 && len(v6) == 0 {
			continue
		}
		v4Src, v4Dst, v4OK := rectangularEgressPairs(v4)
		v6Src, v6Dst, v6OK := rectangularEgressPairs(v6)
		if v4OK && v6OK {
			rule.IPList, rule.Dst = v4Src, v4Dst
			rule.IP6List, rule.Dst6 = v6Src, v6Dst
			out[rule.ID] = rule
			continue
		}
		for _, extra := range splitNonRectangularEgressRule(rule, v4, v4OK, v6, v6OK) {
			out[extra.ID] = extra
		}
	}
	return out
}

func splitNonRectangularEgressRule(rule models.AclRule, v4 []egressIPPair, v4OK bool, v6 []egressIPPair, v6OK bool) []models.AclRule {
	var rules []models.AclRule
	base := rule
	base.IPList, base.Dst, base.IP6List, base.Dst6 = nil, nil, nil, nil
	usedBase := false
	take := func(src4, dst4, src6, dst6 []net.IPNet) {
		r := base
		r.IPList, r.Dst, r.IP6List, r.Dst6 = src4, dst4, src6, dst6
		if !usedBase {
			usedBase = true
			rules = append(rules, r)
			return
		}
		r.ID = fmt.Sprintf("%s#dedup%d", rule.ID, len(rules))
		rules = append(rules, r)
	}
	if v4OK && v6OK {
		return nil
	}
	if v4OK {
		v4Src, v4Dst, _ := rectangularEgressPairs(v4)
		if len(v6) == 0 {
			take(v4Src, v4Dst, nil, nil)
			return rules
		}
		for i, g := range egressPairsBySrc(v6) {
			var dst6 []net.IPNet
			if !g.anyDst {
				dst6 = g.dsts
			}
			if i == 0 {
				take(v4Src, v4Dst, []net.IPNet{g.src}, dst6)
				continue
			}
			take(nil, nil, []net.IPNet{g.src}, dst6)
		}
		return rules
	}
	v6Src, v6Dst, _ := rectangularEgressPairs(v6)
	groups := egressPairsBySrc(v4)
	for i, g := range groups {
		var dst4 []net.IPNet
		if !g.anyDst {
			dst4 = g.dsts
		}
		if i == 0 && v6OK {
			take([]net.IPNet{g.src}, dst4, v6Src, v6Dst)
			continue
		}
		take([]net.IPNet{g.src}, dst4, nil, nil)
	}
	if !v6OK && len(v6) > 0 {
		for _, g := range egressPairsBySrc(v6) {
			var dst6 []net.IPNet
			if !g.anyDst {
				dst6 = g.dsts
			}
			take(nil, nil, []net.IPNet{g.src}, dst6)
		}
	}
	return rules
}

func GetEgressRulesForNode(ctx context.Context, targetnode models.Node) (rules map[string]models.AclRule) {
	rules = make(map[string]models.AclRule)
	taggedNodes := GetTagMapWithNodesByNetwork(ctx, schema.NetworkID(targetnode.Network), true)
	networkNodes := taggedNodes[models.TagID("*")]
	defer func() {
		rules = GetEgressUserRulesForNode(ctx, &targetnode, rules)
		rules = GetUserDeviceEgressRulesForNode(ctx, &targetnode, networkNodes, rules)
		// Policies overlap (All Nodes plus a narrower device policy). The client
		// installs IPList × Dst as separate iptables rules, so drop a pair that
		// an earlier rule already covers. Reverse pairs stay: their src and dst
		// are swapped.
		rules = dedupeEgressAclRules(rules)
	}()

	acls := getNetworkAccessDevicePolicies(ctx, schema.NetworkID(targetnode.Network))
	var targetNodeTags = make(map[models.TagID]struct{})
	targetNodeTags[models.TagID(targetnode.ID.String())] = struct{}{}
	targetNodeTags["*"] = struct{}{}
	if targetnode.IsGw && !servercfg.IsPro {
		targetNodeTags[models.TagID(fmt.Sprintf("%s.%s", targetnode.Network, models.GwTagName))] = struct{}{}
	}

	egs, _ := getEgressByNetwork(targetnode.Network)
	if len(egs) == 0 {
		return
	}
	var egressIDMap = make(map[string]schema.Egress)
	var remoteEgresses = make(map[string]schema.Egress)
	for _, egI := range egs {
		if !egI.Status {
			continue
		}
		if nodeRoutesEgress(&targetnode, &egI) {
			egressIDMap[egI.ID] = egI
		} else {
			remoteEgresses[egI.ID] = egI
		}
	}
	if len(egressIDMap) == 0 && len(remoteEgresses) == 0 {
		return
	}
	for _, acl := range acls {
		if !acl.Enabled {
			continue
		}
		srcTags := ConvAclTagToValueMap(acl.Src)
		dstTags := ConvAclTagToValueMap(acl.Dst)
		selectedIP4, selectedIP6 := getSelectedEgressIPNets(acl.Dst)
		_, dstAll := dstTags["*"]
		aclRule := models.AclRule{
			ID:              acl.ID,
			AllowedProtocol: acl.Proto,
			AllowedPorts:    acl.Port,
			Direction:       acl.AllowedDirection,
			Allowed:         true,
		}
		for egressID, egI := range egressIDMap {
			if _, ok := dstTags[egressID]; ok || dstAll {
				if len(selectedIP4) > 0 || len(selectedIP6) > 0 {
					aclRule.Dst = append(aclRule.Dst, selectedIP4...)
					aclRule.Dst6 = append(aclRule.Dst6, selectedIP6...)
				} else if servercfg.IsPro && IsDomainBasedEgress(egI) && HasEgressDomainAns(egI) {
					for _, domainAnsI := range AllDomainAnsFromEgress(egI) {
						ip, cidr, err := net.ParseCIDR(domainAnsI)
						if err == nil {
							if ip.To4() != nil {
								aclRule.Dst = append(aclRule.Dst, *cidr)
							} else {
								aclRule.Dst6 = append(aclRule.Dst6, *cidr)
							}
						}
					}
				} else {
					AppendEgressPolicyRange(egI, egI.Range, &aclRule.Dst, &aclRule.Dst6)
				}

				_, srcAll := srcTags["*"]
				if srcAll {
					// Enumerate the resources rather than using the mesh range:
					// that range also covers user devices, which would then get
					// the full egress range regardless of their user policy.
					appendNodeIPsToAclRule(&aclRule, taggedNodes[models.TagID("*")], targetnode.ID.String())
					continue
				}
				// get all src tags
				for src := range srcTags {
					// Get peers in the tags and add allowed rules
					appendNodeIPsToAclRule(&aclRule, taggedNodes[models.TagID(src)], targetnode.ID.String())
				}
			}
		}

		if len(aclRule.IPList) > 0 || len(aclRule.IP6List) > 0 {
			aclRule.IPList = UniqueIPNetList(aclRule.IPList)
			aclRule.IP6List = UniqueIPNetList(aclRule.IP6List)
			aclRule.Dst = UniqueIPNetList(aclRule.Dst)
			aclRule.Dst6 = UniqueIPNetList(aclRule.Dst6)
			rules[acl.ID] = aclRule

			// Bi-directional device->egress policies need an explicit reverse rule
			// (egress IPs/range -> src devices) emitted as a separate AclRule, because the
			// downstream firewall generator pairs IPList x Dst rather than expanding the
			// Bi direction into both legs.
			if acl.AllowedDirection == schema.TrafficDirectionBi &&
				(len(aclRule.Dst) > 0 || len(aclRule.Dst6) > 0) {
				revID := acl.ID + egressSiteACLReverseSuffix
				rules[revID] = models.AclRule{
					ID:              revID,
					AllowedProtocol: acl.Proto,
					AllowedPorts:    acl.Port,
					Direction:       acl.AllowedDirection,
					Allowed:         true,
					IPList:          append([]net.IPNet(nil), aclRule.Dst...),
					IP6List:         append([]net.IPNet(nil), aclRule.Dst6...),
					Dst:             append([]net.IPNet(nil), aclRule.IPList...),
					Dst6:            append([]net.IPNet(nil), aclRule.IP6List...),
				}
			}
		}

	}

	for aclID, aclRule := range appendExtClientRemoteEgressFwdRules(ctx, targetnode, acls, remoteEgresses) {
		rules[aclID] = aclRule
	}

	for aclID, aclRule := range appendDeviceRemoteEgressFwdRules(targetnode, acls, remoteEgresses) {
		rules[aclID] = aclRule
	}

	for aclID, aclRule := range appendRelayedEgressFwdRules(ctx, targetnode, acls, taggedNodes, taggedNodes[models.TagID("*")]) {
		rules[aclID] = aclRule
	}

	for aclID, aclRule := range getEgressAclRulesForTargetNode(ctx, targetnode) {
		rules[aclID] = aclRule
	}

	return
}

// appendExtClientRemoteEgressFwdRules emits forward-chain rules for extclients attached
// to targetnode (as their ingress gateway) so traffic to egress ranges hosted on OTHER
// nodes is not dropped at targetnode. Without these, even when the per-policy ingress
// rule allows the packet at the ingress chain, the egress/forward chain on targetnode
// has no matching rule because the remote egress is not in egressIDMap. The emitted
// rules are keyed with the "#ext-fwd" suffix to avoid colliding with the local-egress
// rules keyed by acl.ID, and a "-reverse" companion is added for Bi policies.
func appendExtClientRemoteEgressFwdRules(
	ctx context.Context,
	targetnode models.Node,
	acls []models.Acl,
	remoteEgresses map[string]schema.Egress,
) map[string]models.AclRule {
	out := make(map[string]models.AclRule)
	if len(remoteEgresses) == 0 {
		return out
	}
	extclients, err := listNetworkExtClients(ctx, targetnode.Network)
	if err != nil {
		return out
	}
	attached := extclients[:0:0]
	for _, ec := range extclients {
		if !ec.Enabled {
			continue
		}
		if ec.IngressGatewayID != targetnode.ID.String() {
			continue
		}
		// user-policy extclients are handled by GetEgressUserRulesForNode
		if ec.RemoteAccessClientID != "" {
			continue
		}
		attached = append(attached, ec)
	}
	if len(attached) == 0 {
		return out
	}

	for _, acl := range acls {
		if !acl.Enabled {
			continue
		}
		srcTags := ConvAclTagToValueMap(acl.Src)
		dstTags := ConvAclTagToValueMap(acl.Dst)
		_, srcAll := srcTags["*"]
		_, dstAll := dstTags["*"]
		selectedIP4, selectedIP6 := getSelectedEgressIPNets(acl.Dst)

		var dst4, dst6 []net.IPNet
		for egID, egI := range remoteEgresses {
			if _, ok := dstTags[egID]; !ok && !dstAll {
				continue
			}
			if len(selectedIP4) > 0 || len(selectedIP6) > 0 {
				dst4 = append(dst4, selectedIP4...)
				dst6 = append(dst6, selectedIP6...)
				continue
			}
			if servercfg.IsPro && IsDomainBasedEgress(egI) && HasEgressDomainAns(egI) {
				for _, domainAnsI := range AllDomainAnsFromEgress(egI) {
					ip, cidr, parseErr := net.ParseCIDR(domainAnsI)
					if parseErr != nil {
						continue
					}
					if ip.To4() != nil {
						dst4 = append(dst4, *cidr)
					} else {
						dst6 = append(dst6, *cidr)
					}
				}
				continue
			}
			// at the forward chain on the ingress gw, packets carry the address the
			// extclient was told to use (virtual_range when set, else range).
			egressRange := egI.Range
			if egI.VirtualRange != "" {
				egressRange = egI.VirtualRange
			}
			AppendEgressPolicyRange(egI, egressRange, &dst4, &dst6)
		}
		if len(dst4) == 0 && len(dst6) == 0 {
			continue
		}

		var srcIP4, srcIP6 []net.IPNet
		for _, ec := range attached {
			if !extclientMatchesAclSrc(ec, srcTags, srcAll) {
				continue
			}
			if ec.Address != "" {
				srcIP4 = append(srcIP4, ec.AddressIPNet4())
			}
			if ec.Address6 != "" {
				srcIP6 = append(srcIP6, ec.AddressIPNet6())
			}
		}
		if len(srcIP4) == 0 && len(srcIP6) == 0 {
			continue
		}

		ruleID := acl.ID + "#ext-fwd"
		aclRule := models.AclRule{
			ID:              ruleID,
			AllowedProtocol: acl.Proto,
			AllowedPorts:    acl.Port,
			Direction:       acl.AllowedDirection,
			Allowed:         true,
			IPList:          UniqueIPNetList(srcIP4),
			IP6List:         UniqueIPNetList(srcIP6),
			Dst:             UniqueIPNetList(dst4),
			Dst6:            UniqueIPNetList(dst6),
		}
		out[ruleID] = aclRule

		if acl.AllowedDirection == schema.TrafficDirectionBi &&
			(len(aclRule.Dst) > 0 || len(aclRule.Dst6) > 0) {
			revID := ruleID + egressSiteACLReverseSuffix
			out[revID] = models.AclRule{
				ID:              revID,
				AllowedProtocol: acl.Proto,
				AllowedPorts:    acl.Port,
				Direction:       acl.AllowedDirection,
				Allowed:         true,
				IPList:          append([]net.IPNet(nil), aclRule.Dst...),
				IP6List:         append([]net.IPNet(nil), aclRule.Dst6...),
				Dst:             append([]net.IPNet(nil), aclRule.IPList...),
				Dst6:            append([]net.IPNet(nil), aclRule.IP6List...),
			}
		}
	}

	return out
}

// appendDeviceRemoteEgressFwdRules is the relayed-mesh-device twin of
// appendExtClientRemoteEgressFwdRules: for nodes relayed by targetnode, emit
// forward-chain AclRules so traffic from a relayed device to egress ranges
// hosted on OTHER nodes is not dropped at targetnode. Rules are keyed
// "<acl.ID>#dev-fwd" to avoid colliding with the extclient or local-egress
// keys, and a "-reverse" companion is added for Bi policies.
func appendDeviceRemoteEgressFwdRules(
	targetnode models.Node,
	acls []models.Acl,
	remoteEgresses map[string]schema.Egress,
) map[string]models.AclRule {
	out := make(map[string]models.AclRule)
	if len(remoteEgresses) == 0 || len(targetnode.RelayedNodes) == 0 {
		return out
	}
	var relayed []models.Node
	for _, id := range targetnode.RelayedNodes {
		r, err := getNodeByID(id)
		if err != nil {
			continue
		}
		relayed = append(relayed, r)
	}
	if len(relayed) == 0 {
		return out
	}

	for _, acl := range acls {
		if !acl.Enabled {
			continue
		}
		srcTags := ConvAclTagToValueMap(acl.Src)
		_, srcAll := srcTags["*"]
		dst4, dst6 := computeEgressDstsForAcl(&targetnode, acl, remoteEgresses)
		if len(dst4) == 0 && len(dst6) == 0 {
			continue
		}

		var srcIP4, srcIP6 []net.IPNet
		for _, r := range relayed {
			if !nodeMatchesAclSrc(r, srcTags, srcAll) {
				continue
			}
			if r.Address.IP != nil {
				srcIP4 = append(srcIP4, r.AddressIPNet4())
			}
			if r.Address6.IP != nil {
				srcIP6 = append(srcIP6, r.AddressIPNet6())
			}
		}
		if len(srcIP4) == 0 && len(srcIP6) == 0 {
			continue
		}

		ruleID := acl.ID + "#dev-fwd"
		aclRule := models.AclRule{
			ID:              ruleID,
			AllowedProtocol: acl.Proto,
			AllowedPorts:    acl.Port,
			Direction:       acl.AllowedDirection,
			Allowed:         true,
			IPList:          UniqueIPNetList(srcIP4),
			IP6List:         UniqueIPNetList(srcIP6),
			Dst:             UniqueIPNetList(dst4),
			Dst6:            UniqueIPNetList(dst6),
		}
		out[ruleID] = aclRule

		if acl.AllowedDirection == schema.TrafficDirectionBi &&
			(len(aclRule.Dst) > 0 || len(aclRule.Dst6) > 0) {
			revID := ruleID + egressSiteACLReverseSuffix
			out[revID] = models.AclRule{
				ID:              revID,
				AllowedProtocol: acl.Proto,
				AllowedPorts:    acl.Port,
				Direction:       acl.AllowedDirection,
				Allowed:         true,
				IPList:          append([]net.IPNet(nil), aclRule.Dst...),
				IP6List:         append([]net.IPNet(nil), aclRule.Dst6...),
				Dst:             append([]net.IPNet(nil), aclRule.IPList...),
				Dst6:            append([]net.IPNet(nil), aclRule.IP6List...),
			}
		}
	}

	return out
}

// getExtClientEgressFwRulesOnIngressGw emits []models.FwRule entries for every
// (attached extclient, egress range) pair allowed by an enabled device policy.
// This is the FwRule (IngressInfo.Rules) twin of appendExtClientRemoteEgressFwdRules
// and exists so the ingress gateway's forward chain has the rule even when this
// gateway is not itself an egress gateway (in which case GetEgressRulesForNode
// is never called for it).
func getExtClientEgressFwRulesOnIngressGw(ctx context.Context, node models.Node) (rules []models.FwRule) {
	extclients, err := listNetworkExtClients(ctx, node.Network)
	if err != nil {
		return
	}
	var attached []models.ExtClient
	for _, ec := range extclients {
		if !ec.Enabled {
			continue
		}
		if ec.IngressGatewayID != node.ID.String() {
			continue
		}
		// user-policy extclients are handled by GetFwRulesForUserNodesOnGw
		if ec.RemoteAccessClientID != "" {
			continue
		}
		attached = append(attached, ec)
	}
	if len(attached) == 0 {
		return
	}

	egs, err := getEgressByNetwork(node.Network)
	if err != nil || len(egs) == 0 {
		return
	}
	egByID := make(map[string]schema.Egress, len(egs))
	for _, eg := range egs {
		if !eg.Status {
			continue
		}
		egByID[eg.ID] = eg
	}
	if len(egByID) == 0 {
		return
	}

	acls := getNetworkAccessDevicePolicies(ctx, schema.NetworkID(node.Network))
	for _, acl := range acls {
		if !acl.Enabled {
			continue
		}
		srcTags := ConvAclTagToValueMap(acl.Src)
		_, srcAll := srcTags["*"]
		dst4, dst6 := computeEgressDstsForAcl(&node, acl, egByID)
		if len(dst4) == 0 && len(dst6) == 0 {
			continue
		}
		for _, ec := range attached {
			if !extclientMatchesAclSrc(ec, srcTags, srcAll) {
				continue
			}
			var src4, src6 net.IPNet
			if ec.Address != "" {
				src4 = ec.AddressIPNet4()
			}
			if ec.Address6 != "" {
				src6 = ec.AddressIPNet6()
			}
			rules = append(rules, emitEgressFwRulesForSrc(acl, src4, src6, dst4, dst6)...)
		}
	}
	return
}

// getDeviceEgressFwRulesOnIngressGw is the relayed-mesh-device twin of
// getExtClientEgressFwRulesOnIngressGw: for every node relayed by this gateway,
// emit allow rules to every egress range the relayed device has policy access to.
// Without this the relay's forward chain only allows traffic between the mesh
// network range and the relayed device, so relayed_device -> external_egress_range
// traffic gets dropped here.
func getDeviceEgressFwRulesOnIngressGw(ctx context.Context, node models.Node) (rules []models.FwRule) {
	if len(node.RelayedNodes) == 0 {
		return
	}
	var relayed []models.Node
	for _, id := range node.RelayedNodes {
		r, err := getNodeByID(id)
		if err != nil {
			continue
		}
		relayed = append(relayed, r)
	}
	if len(relayed) == 0 {
		return
	}

	egs, err := getEgressByNetwork(node.Network)
	if err != nil || len(egs) == 0 {
		return
	}
	egByID := make(map[string]schema.Egress, len(egs))
	for _, eg := range egs {
		if !eg.Status {
			continue
		}
		egByID[eg.ID] = eg
	}
	if len(egByID) == 0 {
		return
	}

	acls := getNetworkAccessDevicePolicies(ctx, schema.NetworkID(node.Network))
	for _, acl := range acls {
		if !acl.Enabled {
			continue
		}
		srcTags := ConvAclTagToValueMap(acl.Src)
		_, srcAll := srcTags["*"]
		dst4, dst6 := computeEgressDstsForAcl(&node, acl, egByID)
		if len(dst4) == 0 && len(dst6) == 0 {
			continue
		}
		for _, r := range relayed {
			if !nodeMatchesAclSrc(r, srcTags, srcAll) {
				continue
			}
			var src4, src6 net.IPNet
			if r.Address.IP != nil {
				src4 = r.AddressIPNet4()
			}
			if r.Address6.IP != nil {
				src6 = r.AddressIPNet6()
			}
			rules = append(rules, emitEgressFwRulesForSrc(acl, src4, src6, dst4, dst6)...)
		}
	}
	return
}

const srcEgressInputSuffix = "#src-egress-in"
const relayedEgressFwdSuffix = "#relayed-eg-fwd"
const autoRelayPeerAclSuffix = "#auto-relay-peer"

// appendRelayedEgressFwdRules emits forward-chain AclRules on a relay/gateway for
// egress ranges hosted on RelayedNodes or auto-relayed peers. RelayedAllowedIPs /
// GetAutoRelayPeerIps advertise those ranges via the gateway peer, so ACL-allowed
// mesh traffic to the ranges arrives here and must be allowed. Sources are
// enumerated resource nodes (never the mesh NetworkRange) so user devices stay
// on user-policy paths. Rules are keyed "<acl.ID>#relayed-eg-fwd".
func appendRelayedEgressFwdRules(
	ctx context.Context,
	targetnode models.Node,
	acls []models.Acl,
	taggedNodes map[models.TagID][]models.Node,
	networkNodes []models.Node,
) map[string]models.AclRule {
	out := make(map[string]models.AclRule)
	relayedEgresses := egressesHostedOnForwardedNodes(ctx, targetnode, networkNodes)
	if len(relayedEgresses) == 0 {
		return out
	}
	if taggedNodes == nil {
		taggedNodes = GetTagMapWithNodesByNetwork(ctx, schema.NetworkID(targetnode.Network), true)
	}
	for _, acl := range acls {
		if !acl.Enabled {
			continue
		}
		dst4, dst6 := computeEgressDstsForAcl(&targetnode, acl, relayedEgresses)
		if len(dst4) == 0 && len(dst6) == 0 {
			continue
		}
		srcIP4, srcIP6 := collectDeviceAclSrcIPs(acl, taggedNodes, targetnode.ID.String())
		if len(srcIP4) == 0 && len(srcIP6) == 0 {
			continue
		}
		ruleID := acl.ID + relayedEgressFwdSuffix
		aclRule := models.AclRule{
			ID:              ruleID,
			AllowedProtocol: acl.Proto,
			AllowedPorts:    acl.Port,
			Direction:       acl.AllowedDirection,
			Allowed:         true,
			IPList:          UniqueIPNetList(srcIP4),
			IP6List:         UniqueIPNetList(srcIP6),
			Dst:             UniqueIPNetList(dst4),
			Dst6:            UniqueIPNetList(dst6),
		}
		out[ruleID] = aclRule
		if acl.AllowedDirection == schema.TrafficDirectionBi &&
			(len(aclRule.Dst) > 0 || len(aclRule.Dst6) > 0) {
			revID := ruleID + egressSiteACLReverseSuffix
			out[revID] = models.AclRule{
				ID:              revID,
				AllowedProtocol: acl.Proto,
				AllowedPorts:    acl.Port,
				Direction:       acl.AllowedDirection,
				Allowed:         true,
				IPList:          append([]net.IPNet(nil), aclRule.Dst...),
				IP6List:         append([]net.IPNet(nil), aclRule.Dst6...),
				Dst:             append([]net.IPNet(nil), aclRule.IPList...),
				Dst6:            append([]net.IPNet(nil), aclRule.IP6List...),
			}
		}
	}
	return out
}

// appendAutoRelayPeerAclRules emits ACL-IN AclRules on an auto-relay gateway for
// hairpinned traffic whose destination is an auto-relayed peer overlay.
// networkNodes is the caller's pre-fetched mesh node list for the network.
func appendAutoRelayPeerAclRules(
	ctx context.Context,
	targetnode models.Node,
	acls []models.Acl,
	taggedNodes map[models.TagID][]models.Node,
	networkNodes []models.Node,
) map[string]models.AclRule {
	out := make(map[string]models.AclRule)
	if !targetnode.IsAutoRelay {
		return out
	}
	autoRelayed := nodesAutoRelayedVia(ctx, targetnode, networkNodes)
	if len(autoRelayed) == 0 {
		return out
	}
	if taggedNodes == nil {
		taggedNodes = GetTagMapWithNodesByNetwork(ctx, schema.NetworkID(targetnode.Network), true)
	}
	for _, acl := range acls {
		if !acl.Enabled {
			continue
		}
		dstTags := ConvAclTagToValueMap(acl.Dst)
		_, dstAll := dstTags["*"]
		var dst4, dst6 []net.IPNet
		for _, peer := range autoRelayed {
			if IsUserOwnedDevice(&peer) {
				continue
			}
			if !nodeMatchesAclDst(peer, dstTags, dstAll) {
				continue
			}
			if peer.Address.IP != nil {
				dst4 = append(dst4, peer.AddressIPNet4())
			}
			if peer.Address6.IP != nil {
				dst6 = append(dst6, peer.AddressIPNet6())
			}
		}
		if len(dst4) == 0 && len(dst6) == 0 {
			continue
		}
		srcIP4, srcIP6 := collectDeviceAclSrcIPs(acl, taggedNodes, targetnode.ID.String())
		if len(srcIP4) == 0 && len(srcIP6) == 0 {
			continue
		}
		ruleID := acl.ID + autoRelayPeerAclSuffix
		aclRule := models.AclRule{
			ID:              ruleID,
			AllowedProtocol: acl.Proto,
			AllowedPorts:    acl.Port,
			Direction:       acl.AllowedDirection,
			Allowed:         true,
			IPList:          UniqueIPNetList(srcIP4),
			IP6List:         UniqueIPNetList(srcIP6),
			Dst:             UniqueIPNetList(dst4),
			Dst6:            UniqueIPNetList(dst6),
		}
		out[ruleID] = aclRule
		if acl.AllowedDirection == schema.TrafficDirectionBi &&
			(len(aclRule.Dst) > 0 || len(aclRule.Dst6) > 0) {
			revID := ruleID + egressSiteACLReverseSuffix
			out[revID] = models.AclRule{
				ID:              revID,
				AllowedProtocol: acl.Proto,
				AllowedPorts:    acl.Port,
				Direction:       acl.AllowedDirection,
				Allowed:         true,
				IPList:          append([]net.IPNet(nil), aclRule.Dst...),
				IP6List:         append([]net.IPNet(nil), aclRule.Dst6...),
				Dst:             append([]net.IPNet(nil), aclRule.IPList...),
				Dst6:            append([]net.IPNet(nil), aclRule.IP6List...),
			}
		}
	}
	return out
}

// getRelayedEgressFwRulesOnGw is the IngressInfo.Rules twin of
// appendRelayedEgressFwdRules. relayedEgresses must be precomputed by the caller
// (typically via egressesHostedOnNodes on a shared forwarded set).
func getRelayedEgressFwRulesOnGw(ctx context.Context, node models.Node, relayedEgresses map[string]schema.Egress) (rules []models.FwRule) {
	if len(relayedEgresses) == 0 {
		return
	}
	taggedNodes := GetTagMapWithNodesByNetwork(ctx, schema.NetworkID(node.Network), true)
	acls := getNetworkAccessDevicePolicies(ctx, schema.NetworkID(node.Network))
	for _, acl := range acls {
		if !acl.Enabled {
			continue
		}
		dst4, dst6 := computeEgressDstsForAcl(&node, acl, relayedEgresses)
		if len(dst4) == 0 && len(dst6) == 0 {
			continue
		}
		srcIP4, srcIP6 := collectDeviceAclSrcIPs(acl, taggedNodes, node.ID.String())
		for _, src4 := range srcIP4 {
			rules = append(rules, emitEgressFwRulesForSrc(acl, src4, net.IPNet{}, dst4, dst6)...)
		}
		for _, src6 := range srcIP6 {
			rules = append(rules, emitEgressFwRulesForSrc(acl, net.IPNet{}, src6, dst4, dst6)...)
		}
	}
	return
}

// getDefaultRelayedEgressFwRulesOnGw allows All Resources (resource nodes only,
// never the mesh NetworkRange) to reach egress ranges hosted on RelayedNodes /
// auto-relayed peers when the default device policy is enabled.
// relayedEgresses must be precomputed by the caller.
func getDefaultRelayedEgressFwRulesOnGw(ctx context.Context, node models.Node, relayedEgresses map[string]schema.Egress) (rules []models.FwRule) {
	if len(relayedEgresses) == 0 {
		return
	}
	var dst4, dst6 []net.IPNet
	for _, egI := range relayedEgresses {
		egressRange := egI.Range
		if egI.VirtualRange != "" {
			egressRange = egI.VirtualRange
		}
		if servercfg.IsPro && IsDomainBasedEgress(egI) && HasEgressDomainAns(egI) {
			for _, domainAnsI := range AllDomainAnsFromEgress(egI) {
				AppendEgressPolicyRange(egI, domainAnsI, &dst4, &dst6)
			}
			continue
		}
		AppendEgressPolicyRange(egI, egressRange, &dst4, &dst6)
	}
	dst4 = UniqueIPNetList(dst4)
	dst6 = UniqueIPNetList(dst6)
	if len(dst4) == 0 && len(dst6) == 0 {
		return
	}
	allowAll := models.Acl{
		Proto:            schema.ALL,
		AllowedDirection: schema.TrafficDirectionBi,
	}
	resources := GetTagMapWithNodesByNetwork(ctx, schema.NetworkID(node.Network), true)[models.TagID("*")]
	for _, srcNode := range resources {
		if srcNode.ID == node.ID || IsUserOwnedDevice(&srcNode) {
			continue
		}
		var src4, src6 net.IPNet
		if !srcNode.IsStatic && srcNode.Address.IP != nil {
			src4 = srcNode.AddressIPNet4()
		}
		if !srcNode.IsStatic && srcNode.Address6.IP != nil {
			src6 = srcNode.AddressIPNet6()
		}
		if srcNode.IsStatic && srcNode.StaticNode.Address != "" {
			src4 = srcNode.StaticNode.AddressIPNet4()
		}
		if srcNode.IsStatic && srcNode.StaticNode.Address6 != "" {
			src6 = srcNode.StaticNode.AddressIPNet6()
		}
		rules = append(rules, emitEgressFwRulesForSrc(allowAll, src4, src6, dst4, dst6)...)
	}
	return
}

// nodesAutoRelayedVia returns mesh nodes that have at least one AutoRelayedPeers
// entry pointing at gw. Callers should pass a pre-fetched networkNodes slice
// (e.g. PeerGraph.NetworkNodes); when nil, falls back to listNetworkNodes.
func nodesAutoRelayedVia(ctx context.Context, gw models.Node, networkNodes []models.Node) []models.Node {
	if !gw.IsAutoRelay {
		return nil
	}
	if networkNodes == nil {
		nodes, err := listNetworkNodes(ctx, gw.Network)
		if err != nil {
			return nil
		}
		networkNodes = nodes
	}
	gwID := gw.ID.String()
	seen := make(map[string]struct{})
	var out []models.Node
	for _, n := range networkNodes {
		if n.ID == gw.ID {
			continue
		}
		if n.Mutex != nil {
			n.Mutex.Lock()
		}
		peers := n.AutoRelayedPeers
		if n.Mutex != nil {
			n.Mutex.Unlock()
		}
		for _, relayID := range peers {
			if relayID != gwID {
				continue
			}
			id := n.ID.String()
			if _, ok := seen[id]; ok {
				break
			}
			seen[id] = struct{}{}
			out = append(out, n)
			break
		}
	}
	return out
}

// nodesForwardedByGateway returns RelayedNodes ∪ auto-relayed peers via this gw.
// networkNodes is the caller's pre-fetched mesh node list (may be nil); RelayedNodes
// are resolved from it first, with a single GetNodesByIDs for any IDs still missing.
func nodesForwardedByGateway(ctx context.Context, gw models.Node, networkNodes []models.Node) []models.Node {
	seen := make(map[string]struct{})
	var out []models.Node
	add := func(n models.Node) {
		id := n.ID.String()
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		out = append(out, n)
	}
	if len(gw.RelayedNodes) > 0 {
		fromCache := make(map[string]models.Node, len(networkNodes))
		for i := range networkNodes {
			fromCache[networkNodes[i].ID.String()] = networkNodes[i]
		}
		var missing []string
		for _, id := range gw.RelayedNodes {
			if r, ok := fromCache[id]; ok {
				add(r)
				continue
			}
			missing = append(missing, id)
		}
		if len(missing) > 0 {
			if byID, err := getNodesByIDs(ctx, missing); err == nil {
				for _, r := range byID {
					add(r)
				}
			}
		}
	}
	for _, n := range nodesAutoRelayedVia(ctx, gw, networkNodes) {
		add(n)
	}
	return out
}

// egressesHostedOnForwardedNodes returns enabled egresses whose routing
// membership includes any RelayedNode or auto-relayed peer of targetnode.
// networkNodes is the caller's pre-fetched mesh node list (may be nil).
func egressesHostedOnForwardedNodes(ctx context.Context, targetnode models.Node, networkNodes []models.Node) map[string]schema.Egress {
	return egressesHostedOnNodes(nodesForwardedByGateway(ctx, targetnode, networkNodes), targetnode.Network)
}

// egressesHostedOnNodes returns enabled egresses whose routing membership
// includes any node in forwarded. Callers that already resolved the forwarded
// set should use this to avoid a second nodesForwardedByGateway walk.
func egressesHostedOnNodes(forwarded []models.Node, network string) map[string]schema.Egress {
	out := make(map[string]schema.Egress)
	if len(forwarded) == 0 {
		return out
	}
	egs, err := getEgressByNetwork(network)
	if err != nil {
		return out
	}
	for _, eg := range egs {
		if !eg.Status {
			continue
		}
		for _, r := range forwarded {
			if relayedNodeHostsEgress(r, eg) {
				out[eg.ID] = eg
				break
			}
		}
	}
	return out
}

func relayedNodeHostsEgress(relayed models.Node, eg schema.Egress) bool {
	if _, ok := eg.Nodes[relayed.ID.String()]; ok {
		return true
	}
	if len(eg.Tags) == 0 || len(relayed.Tags) == 0 {
		return false
	}
	if relayed.Mutex != nil {
		relayed.Mutex.Lock()
		defer relayed.Mutex.Unlock()
	}
	for tagID := range relayed.Tags {
		if _, ok := eg.Tags[tagID.String()]; ok {
			return true
		}
	}
	return false
}

// collectDeviceAclSrcIPs returns overlay addresses for every resource matching
// acl.Src (excluding skipID and user devices). For src=* it uses the All
// Resources tag map entry — never the mesh NetworkRange.
func collectDeviceAclSrcIPs(
	acl models.Acl,
	taggedNodes map[models.TagID][]models.Node,
	skipID string,
) (src4, src6 []net.IPNet) {
	tmp := models.AclRule{}
	srcTags := ConvAclTagToValueMap(acl.Src)
	_, srcAll := srcTags["*"]
	if srcAll {
		appendNodeIPsToAclRule(&tmp, taggedNodes[models.TagID("*")], skipID)
	} else {
		for src := range srcTags {
			appendNodeIPsToAclRule(&tmp, taggedNodes[models.TagID(src)], skipID)
		}
	}
	return tmp.IPList, tmp.IP6List
}

// RelayedEgressFwdAclRulesForNode returns AclRules for egress ranges hosted on
// RelayedNodes / auto-relayed peers, plus auto-relay peer overlay ACL-IN rules.
// Used by peer-update when the relay is not itself an egress gw.
// networkNodes is the caller's pre-fetched mesh node list (may be nil).
func RelayedEgressFwdAclRulesForNode(ctx context.Context, node models.Node, networkNodes []models.Node) map[string]models.AclRule {
	acls := getNetworkAccessDevicePolicies(ctx, schema.NetworkID(node.Network))
	taggedNodes := GetTagMapWithNodesByNetwork(ctx, schema.NetworkID(node.Network), true)
	out := appendRelayedEgressFwdRules(ctx, node, acls, taggedNodes, networkNodes)
	for id, rule := range appendAutoRelayPeerAclRules(ctx, node, acls, taggedNodes, networkNodes) {
		out[id] = rule
	}
	return out
}

// EgressesHostedOnForwardedNodes returns enabled egresses whose routing membership
// includes any RelayedNode or auto-relayed peer of node. Used by host-backed
// user-device ACL hooks (NM-356) — not by RAC. networkNodes may be nil.
// Tests may override.
var EgressesHostedOnForwardedNodes = func(ctx context.Context, node models.Node, networkNodes []models.Node) map[string]schema.Egress {
	return egressesHostedOnForwardedNodes(ctx, node, networkNodes)
}

// NodesAutoRelayedViaGateway returns mesh nodes that hairpin at least one peer
// through gw via AutoRelayedPeers. networkNodes may be nil. Tests may override.
var NodesAutoRelayedViaGateway = func(ctx context.Context, gw models.Node, networkNodes []models.Node) []models.Node {
	return nodesAutoRelayedVia(ctx, gw, networkNodes)
}

// computeEgressDstsForAcl returns the IPv4 and IPv6 destination CIDRs an acl
// grants access to across egByID, viewed from node's perspective: the
// destination address a source on this node sees depends on whether the node
// owns the egress (use Range) or not (prefer VirtualRange when set). Ownership
// is e.Nodes or a matching e.Tags entry. Selected
// egress IPs (NetmakerIPAclID entries in acl.Dst) take precedence over the
// egress range, and domain answers take precedence over Range when configured.
func computeEgressDstsForAcl(
	node *models.Node,
	acl models.Acl,
	egByID map[string]schema.Egress,
) (dst4, dst6 []net.IPNet) {
	dstTags := ConvAclTagToValueMap(acl.Dst)
	_, dstAll := dstTags["*"]
	selectedIP4, selectedIP6 := getSelectedEgressIPNets(acl.Dst)
	for egID, egI := range egByID {
		if _, ok := dstTags[egID]; !ok && !dstAll {
			continue
		}
		if len(selectedIP4) > 0 || len(selectedIP6) > 0 {
			dst4 = append(dst4, selectedIP4...)
			dst6 = append(dst6, selectedIP6...)
			continue
		}
		if servercfg.IsPro && IsDomainBasedEgress(egI) && HasEgressDomainAns(egI) {
			for _, domainAnsI := range AllDomainAnsFromEgress(egI) {
				ip, cidr, parseErr := net.ParseCIDR(domainAnsI)
				if parseErr != nil {
					continue
				}
				if ip.To4() != nil {
					dst4 = append(dst4, *cidr)
				} else {
					dst6 = append(dst6, *cidr)
				}
			}
			continue
		}
		nodeOwnsEgress := nodeRoutesEgress(node, &egI)
		egressRange := egI.Range
		if !nodeOwnsEgress && egI.VirtualRange != "" {
			egressRange = egI.VirtualRange
		}
		AppendEgressPolicyRange(egI, egressRange, &dst4, &dst6)
	}
	return
}

// emitEgressFwRulesForSrc emits FwRule entries for a single src address pair
// against the dst CIDRs. For Bi-directional acls a reverse leg is also emitted
// so return traffic from the egress range back to the source is allowed.
// Zero-valued IPNets (IP == nil) are treated as "this address family not present".
func emitEgressFwRulesForSrc(acl models.Acl, src4, src6 net.IPNet, dst4, dst6 []net.IPNet) (rules []models.FwRule) {
	if src4.IP != nil {
		for _, cidr := range dst4 {
			rules = append(rules, models.FwRule{
				SrcIP:           src4,
				DstIP:           cidr,
				AllowedProtocol: acl.Proto,
				AllowedPorts:    acl.Port,
				Allow:           true,
			})
		}
	}
	if src6.IP != nil {
		for _, cidr := range dst6 {
			rules = append(rules, models.FwRule{
				SrcIP:           src6,
				DstIP:           cidr,
				AllowedProtocol: acl.Proto,
				AllowedPorts:    acl.Port,
				Allow:           true,
			})
		}
	}
	if acl.AllowedDirection != schema.TrafficDirectionBi {
		return
	}
	if src4.IP != nil {
		for _, cidr := range dst4 {
			rules = append(rules, models.FwRule{
				SrcIP:           cidr,
				DstIP:           src4,
				AllowedProtocol: acl.Proto,
				AllowedPorts:    acl.Port,
				Allow:           true,
			})
		}
	}
	if src6.IP != nil {
		for _, cidr := range dst6 {
			rules = append(rules, models.FwRule{
				SrcIP:           cidr,
				DstIP:           src6,
				AllowedProtocol: acl.Proto,
				AllowedPorts:    acl.Port,
				Allow:           true,
			})
		}
	}
	return
}

// extclientMatchesAclSrc reports whether an extclient is permitted as a source by an acl,
// matching on its ClientID or any of its tags (mirroring how AddTagMapWithStaticNodes
// keys the tag map).
func extclientMatchesAclSrc(ec models.ExtClient, srcTags map[string]struct{}, srcAll bool) bool {
	if srcAll {
		return true
	}
	if _, ok := srcTags[ec.ClientID]; ok {
		return true
	}
	if ec.Mutex != nil {
		ec.Mutex.Lock()
		defer ec.Mutex.Unlock()
	}
	for tag := range ec.Tags {
		if _, ok := srcTags[tag.String()]; ok {
			return true
		}
	}
	return false
}

// appendNodeIPsToAclRule adds the overlay addresses of nodes to aclRule's source
// lists, skipping skipID (usually the rule's own node) and user devices. It is
// used where a blanket mesh range would otherwise be the source: that range also
// covers user devices, which resource policies must not grant.
func appendNodeIPsToAclRule(aclRule *models.AclRule, nodes []models.Node, skipID string) {
	if aclRule == nil {
		return
	}
	for _, node := range nodes {
		if node.ID.String() == skipID || IsUserOwnedDevice(&node) {
			continue
		}
		if !node.IsStatic && node.Address.IP != nil {
			aclRule.IPList = append(aclRule.IPList, node.AddressIPNet4())
		}
		if !node.IsStatic && node.Address6.IP != nil {
			aclRule.IP6List = append(aclRule.IP6List, node.AddressIPNet6())
		}
		if node.IsStatic && node.StaticNode.Address != "" {
			aclRule.IPList = append(aclRule.IPList, node.StaticNode.AddressIPNet4())
		}
		if node.IsStatic && node.StaticNode.Address6 != "" {
			aclRule.IP6List = append(aclRule.IP6List, node.StaticNode.AddressIPNet6())
		}
	}
}

// nodeMatchesAclSrc reports whether a mesh node is permitted as a source by an acl,
// matching on its node UUID or any of its tags.
func nodeMatchesAclSrc(n models.Node, srcTags map[string]struct{}, srcAll bool) bool {
	return nodeMatchesAclTagSet(n, srcTags, srcAll)
}

// nodeMatchesAclDst reports whether a mesh node is permitted as a destination by an acl.
func nodeMatchesAclDst(n models.Node, dstTags map[string]struct{}, dstAll bool) bool {
	return nodeMatchesAclTagSet(n, dstTags, dstAll)
}

func nodeMatchesAclTagSet(n models.Node, tags map[string]struct{}, matchAll bool) bool {
	if matchAll {
		// All Resources covers resources only; user devices are covered by
		// All Users on their owner's user policies.
		return !IsUserOwnedDevice(&n)
	}
	if _, ok := tags[n.ID.String()]; ok {
		return true
	}
	if n.Mutex != nil {
		n.Mutex.Lock()
		defer n.Mutex.Unlock()
	}
	for tag := range n.Tags {
		if _, ok := tags[tag.String()]; ok {
			return true
		}
	}
	return false
}

func GetAclRuleForInetGw(targetnode models.Node) (rules map[string]models.AclRule) {
	rules = make(map[string]models.AclRule)
	ctx := scope.WithContext(db.WithContext(context.TODO()), scope.TenantScope, targetnode.TenantID)
	if targetnode.IsInternetGateway || NodeIsInternetEgressRouter(ctx, targetnode.ID.String(), targetnode.Network) {
		aclRule := models.AclRule{
			ID:              fmt.Sprintf("%s-inet-gw-internal-rule", targetnode.ID.String()),
			AllowedProtocol: schema.ALL,
			AllowedPorts:    []string{},
			Direction:       schema.TrafficDirectionBi,
			Allowed:         true,
		}
		// Enumerate the resources instead of the mesh range: the range covers
		// user devices too, and this rule's destination is every address, so it
		// would override any IP restriction on their user policies. User devices
		// get internet egress from their own user-policy rules.
		appendNodeIPsToAclRule(&aclRule, GetTagMapWithNodesByNetwork(ctx, schema.NetworkID(targetnode.Network), true)["*"], "")
		if targetnode.NetworkRange.IP != nil && len(aclRule.IPList) > 0 {
			_, allIpv4, _ := net.ParseCIDR(IPv4Network)
			aclRule.Dst = append(aclRule.Dst, *allIpv4)
		}
		if targetnode.NetworkRange6.IP != nil && len(aclRule.IP6List) > 0 {
			_, allIpv6, _ := net.ParseCIDR(IPv6Network)
			aclRule.Dst6 = append(aclRule.Dst6, *allIpv6)
		}
		if len(aclRule.IPList) == 0 && len(aclRule.IP6List) == 0 {
			return
		}
		aclRule.IPList = UniqueIPNetList(aclRule.IPList)
		aclRule.IP6List = UniqueIPNetList(aclRule.IP6List)
		rules[aclRule.ID] = aclRule
	}
	return
}

// Compare two IPs and return true if ip1 < ip2
func lessIP(ip1, ip2 net.IP) bool {
	ip1 = ip1.To16() // Ensure IPv4 is converted to IPv6-mapped format
	ip2 = ip2.To16()
	return string(ip1) < string(ip2)
}

// Sort by IP first, then by prefix length
func sortIPNets(ipNets []net.IPNet) {
	sort.Slice(ipNets, func(i, j int) bool {
		ip1, ip2 := ipNets[i].IP, ipNets[j].IP
		mask1, _ := ipNets[i].Mask.Size()
		mask2, _ := ipNets[j].Mask.Size()

		// Compare IPs first
		if ip1.Equal(ip2) {
			return mask1 < mask2 // If same IP, sort by subnet mask size
		}
		return lessIP(ip1, ip2)
	})
}

func UniqueIPNetList(ipnets []net.IPNet) []net.IPNet {
	uniqueMap := make(map[string]net.IPNet)

	for _, ipnet := range ipnets {
		key := ipnet.String() // Uses CIDR notation as a unique key
		if _, exists := uniqueMap[key]; !exists {
			uniqueMap[key] = ipnet
		}
	}

	// Convert map back to slice
	uniqueList := make([]net.IPNet, 0, len(uniqueMap))
	for _, ipnet := range uniqueMap {
		uniqueList = append(uniqueList, ipnet)
	}
	sortIPNets(uniqueList)
	return uniqueList
}

func NormalizeIPOrCIDR(value string) (string, error) {
	if value == "" {
		return "", errors.New("empty ip/cidr value")
	}
	if normalizedCIDR, err := NormalizeCIDR(value); err == nil {
		return normalizedCIDR, nil
	}
	ip := net.ParseIP(value)
	if ip == nil {
		return "", errors.New("invalid ip/cidr value: " + value)
	}
	if ip.To4() != nil {
		return (&net.IPNet{IP: ip.To4(), Mask: net.CIDRMask(32, 32)}).String(), nil
	}
	return (&net.IPNet{IP: ip.To16(), Mask: net.CIDRMask(128, 128)}).String(), nil
}

func cidrContainsCIDR(parent, child *net.IPNet) bool {
	if parent == nil || child == nil {
		return false
	}
	parentBits, _ := parent.Mask.Size()
	childBits, _ := child.Mask.Size()
	if childBits < parentBits {
		return false
	}
	if !parent.Contains(child.IP) {
		return false
	}
	last := make(net.IP, len(child.IP))
	copy(last, child.IP)
	for i := 0; i < len(child.Mask); i++ {
		last[i] |= ^child.Mask[i]
	}
	return parent.Contains(last)
}

// aclPolicyEgressCIDRs returns CIDRs used to validate selected IPs on an ACL
// that references this egress. Internet egress uses "*" (not a CIDR), so it is
// expanded to 0.0.0.0/0 and ::/0. Domain/app egress with no range is skipped.
func aclPolicyEgressCIDRs(e schema.Egress) ([]*net.IPNet, error) {
	if IsEgressInternetGateway(e) {
		cidrs := make([]*net.IPNet, 0, 2)
		for _, r := range ExpandEgressRouteRanges(e, true) {
			_, cidr, err := net.ParseCIDR(r)
			if err != nil {
				continue
			}
			cidrs = append(cidrs, cidr)
		}
		return cidrs, nil
	}
	if e.Range == "" {
		return nil, nil
	}
	_, cidr, err := net.ParseCIDR(e.Range)
	if err != nil {
		return nil, errors.New("invalid egress range")
	}
	return []*net.IPNet{cidr}, nil
}

func NormalizeAndValidateAclEgressIPs(acl *models.Acl) error {
	if acl == nil {
		return nil
	}
	egressCIDRs := []*net.IPNet{}
	for _, dst := range acl.Dst {
		if dst.ID != schema.EgressID || dst.Value == "*" {
			continue
		}
		e, err := getEgressByID(dst.Value)
		if err != nil {
			return errors.New("invalid egress")
		}
		cidrs, err := aclPolicyEgressCIDRs(e)
		if err != nil {
			return err
		}
		egressCIDRs = append(egressCIDRs, cidrs...)
	}
	for i := range acl.Dst {
		if acl.Dst[i].ID != schema.NetmakerIPAclID {
			continue
		}
		if len(egressCIDRs) == 0 {
			return errors.New("egress ip destination requires at least one egress destination")
		}
		normalized, err := NormalizeIPOrCIDR(acl.Dst[i].Value)
		if err != nil {
			return err
		}
		_, cidr, err := net.ParseCIDR(normalized)
		if err != nil {
			return err
		}
		allowed := false
		for _, egressCIDR := range egressCIDRs {
			if cidrContainsCIDR(egressCIDR, cidr) {
				allowed = true
				break
			}
		}
		if !allowed {
			return errors.New("selected ip/cidr " + normalized + " is outside the egress range")
		}
		acl.Dst[i].Value = normalized
	}
	srcEgressCIDRs := []*net.IPNet{}
	for _, src := range acl.Src {
		if src.ID != schema.EgressID || src.Value == "*" {
			continue
		}
		e, err := getEgressByID(src.Value)
		if err != nil {
			return errors.New("invalid egress")
		}
		cidrs, err := aclPolicyEgressCIDRs(e)
		if err != nil {
			return err
		}
		srcEgressCIDRs = append(srcEgressCIDRs, cidrs...)
	}
	for i := range acl.Src {
		if acl.Src[i].ID != schema.NetmakerIPAclID {
			continue
		}
		if len(srcEgressCIDRs) == 0 {
			return errors.New("egress ip source requires at least one egress source")
		}
		normalized, err := NormalizeIPOrCIDR(acl.Src[i].Value)
		if err != nil {
			return err
		}
		_, cidr, err := net.ParseCIDR(normalized)
		if err != nil {
			return err
		}
		allowed := false
		for _, egressCIDR := range srcEgressCIDRs {
			if cidrContainsCIDR(egressCIDR, cidr) {
				allowed = true
				break
			}
		}
		if !allowed {
			return errors.New("selected ip/cidr " + normalized + " is outside the src egress range")
		}
		acl.Src[i].Value = normalized
	}
	return nil
}

func getSelectedEgressIPNets(dstTags []models.AclPolicyTag) (dst4, dst6 []net.IPNet) {
	for _, dst := range dstTags {
		if dst.ID != schema.NetmakerIPAclID {
			continue
		}
		normalized, err := NormalizeIPOrCIDR(dst.Value)
		if err != nil {
			continue
		}
		ip, cidr, err := net.ParseCIDR(normalized)
		if err != nil {
			continue
		}
		if ip.To4() != nil {
			dst4 = append(dst4, *cidr)
		} else {
			dst6 = append(dst6, *cidr)
		}
	}
	return
}

// validateCENetworkAclProtoAndPorts rejects protocol/port scoping on CE.
// Network-access policies must be all-protocols / all-ports (type Any).
func validateCENetworkAclProtoAndPorts(acl models.Acl) error {
	if servercfg.IsPro || !acl.IsNetworkAccess() {
		return nil
	}
	if acl.ServiceType != "" && acl.ServiceType != models.Any {
		return errors.New("custom protocol and port policies are not allowed on CE")
	}
	if acl.Proto != "" && acl.Proto != schema.ALL {
		return errors.New("custom protocols are not allowed on CE")
	}
	if len(acl.Port) > 0 {
		return errors.New("custom ports are not allowed on CE")
	}
	return nil
}

func checkIfAclTagisValid(ctx context.Context, a models.Acl, t models.AclPolicyTag, isSrc bool) (err error) {
	switch t.ID {
	case schema.NodeID:
		if a.RuleType == schema.UserPolicy && isSrc {
			return errors.New("user policy source mismatch")
		}
		_, nodeErr := GetNodeByID(t.Value)
		if nodeErr != nil {
			_, staticNodeErr := GetExtClient(ctx, t.Value, a.NetworkID.String())
			if staticNodeErr != nil {
				return errors.New("invalid node " + t.Value)
			}
		}
	case schema.EgressID, schema.EgressRange:
		e := schema.Egress{
			ID: t.Value,
		}
		err := e.Get(ctx)
		if err != nil {
			return errors.New("invalid egress")
		}
	case schema.NetmakerIPAclID:
		_, err := NormalizeIPOrCIDR(t.Value)
		if err != nil {
			return err
		}
	case schema.UserAclID:
		if a.RuleType == schema.DevicePolicy {
			return errors.New("device policy source mismatch")
		}
		if !isSrc {
			return errors.New("user cannot be added to destination")
		}
		if t.Value == "*" {
			return nil
		}
		userCheck := &schema.User{Username: t.Value}
		if err := userCheck.Get(ctx); err != nil {
			return errors.New("invalid user " + t.Value)
		}
	case schema.UserGroupAclID:
		// User groups remain Pro-only.
		return errors.New("user groups are not supported")
	default:
		return errors.New("invalid policy")
	}
	return nil
}

var IsAclPolicyValid = func(ctx context.Context, acl models.Acl) (err error) {
	if acl.IsManagedAccess() {
		if err := ValidateManagedAccessAcl(acl); err != nil {
			return err
		}
	} else if err := ValidateNetworkAccessAcl(acl); err != nil {
		return err
	}

	// Device/resource policies on CE must be bidirectional. User policies are
	// always unidirectional (users → resources).
	if acl.RuleType == schema.DevicePolicy && acl.IsNetworkAccess() &&
		acl.AllowedDirection == schema.TrafficDirectionUni {
		return errors.New("uni traffic flow not allowed on CE")
	}
	if err := validateCENetworkAclProtoAndPorts(acl); err != nil {
		return err
	}
	switch acl.RuleType {
	case schema.UserPolicy:
		for _, srcI := range acl.Src {
			if srcI.Value == "*" {
				if srcI.ID != schema.UserAclID {
					return errors.New("user policy source mismatch")
				}
				continue
			}
			if srcI.ID == schema.UserGroupAclID {
				return errors.New("user groups are not supported")
			}
			if err = checkIfAclTagisValid(ctx, acl, srcI, true); err != nil {
				return err
			}
		}
		for _, dstI := range acl.Dst {
			if dstI.Value == "*" {
				continue
			}
			if dstI.ID == schema.NodeTagID && dstI.Value == fmt.Sprintf("%s.%s", acl.NetworkID.String(), models.GwTagName) {
				continue
			}
			if err = checkIfAclTagisValid(ctx, acl, dstI, false); err != nil {
				return err
			}
		}
	case schema.DevicePolicy:
		for _, srcI := range acl.Src {
			if srcI.Value == "*" {
				continue
			}
			if srcI.ID == schema.NodeTagID && srcI.Value == fmt.Sprintf("%s.%s", acl.NetworkID.String(), models.GwTagName) {
				continue
			}
			if err = checkIfAclTagisValid(ctx, acl, srcI, true); err != nil {
				return err
			}
		}
		for _, dstI := range acl.Dst {

			if dstI.Value == "*" {
				continue
			}
			if dstI.ID == schema.NodeTagID && dstI.Value == fmt.Sprintf("%s.%s", acl.NetworkID.String(), models.GwTagName) {
				continue
			}
			if err = checkIfAclTagisValid(ctx, acl, dstI, false); err != nil {
				return
			}
		}
	default:
		return errors.New("unknown acl policy type " + string(acl.RuleType))
	}
	if err := NormalizeAndValidateAclEgressIPs(&acl); err != nil {
		return err
	}
	return nil
}

var IsPeerAllowed = func(ctx context.Context, node, peer models.Node, checkDefaultPolicy bool) bool {
	var nodeId, peerId string
	// if node.IsGw && peer.IsRelayed && peer.RelayedBy == node.ID.String() {
	// 	return true
	// }
	// if peer.IsGw && node.IsRelayed && node.RelayedBy == peer.ID.String() {
	// 	return true
	// }
	if node.IsStatic {
		nodeId = node.StaticNode.ClientID
		node = models.ConvertToStaticNode(node.StaticNode)
	} else {
		nodeId = node.ID.String()
	}
	if peer.IsStatic {
		peerId = peer.StaticNode.ClientID
		peer = models.ConvertToStaticNode(peer.StaticNode)
	} else {
		peerId = peer.ID.String()
	}

	peerTags := make(map[models.TagID]struct{})
	nodeTags := make(map[models.TagID]struct{})
	nodeTags[models.TagID(nodeId)] = struct{}{}
	peerTags[models.TagID(peerId)] = struct{}{}
	if peer.IsGw {
		peerTags[models.TagID(fmt.Sprintf("%s.%s", peer.Network, models.GwTagName))] = struct{}{}
	}
	if node.IsGw {
		nodeTags[models.TagID(fmt.Sprintf("%s.%s", node.Network, models.GwTagName))] = struct{}{}
	}
	if checkDefaultPolicy {
		// check default policy if all allowed return true
		defaultPolicy, err := GetDefaultPolicy(ctx, schema.NetworkID(node.Network), schema.DevicePolicy)
		if err == nil {
			if defaultPolicy.Enabled {
				return true
			}
		}

	}
	// list device policies
	policies := ListNetworkAccessDevicePolicies(ctx, schema.NetworkID(peer.Network))
	srcMap := make(map[string]struct{})
	dstMap := make(map[string]struct{})
	defer func() {
		srcMap = nil
		dstMap = nil
	}()
	for _, policy := range policies {
		if !policy.Enabled {
			continue
		}
		if IsEgressRoutingPolicyAllowedForNodes(policy, node, peer) {
			return true
		}

		srcMap = ConvAclTagToValueMap(policy.Src)
		dstMap = ConvAclTagToValueMap(policy.Dst)
		for _, dst := range policy.Dst {
			if dst.ID == schema.EgressID {
				e := schema.Egress{ID: dst.Value}
				err := e.Get(ctx)
				if err == nil && e.Status {
					for nodeID := range e.Nodes {
						dstMap[nodeID] = struct{}{}
					}
				}
			}
		}
		if CheckTagGroupPolicy(srcMap, dstMap, node, peer, nodeTags, peerTags) {
			return true
		}

	}
	return false
}

func CheckTagGroupPolicy(srcMap, dstMap map[string]struct{}, node, peer models.Node,
	nodeTags, peerTags map[models.TagID]struct{}) bool {
	// check for node ID
	if _, ok := srcMap[node.ID.String()]; ok {
		if _, ok = dstMap[peer.ID.String()]; ok {
			return true
		}

	}
	if _, ok := dstMap[node.ID.String()]; ok {
		if _, ok = srcMap[peer.ID.String()]; ok {
			return true
		}
	}

	for tagID := range nodeTags {
		if _, ok := dstMap[tagID.String()]; ok {
			if _, ok := srcMap["*"]; ok {
				return true
			}
			for tagID := range peerTags {
				if _, ok := srcMap[tagID.String()]; ok {
					return true
				}
			}
		}
		if _, ok := srcMap[tagID.String()]; ok {
			if _, ok := dstMap["*"]; ok {
				return true
			}
			for tagID := range peerTags {
				if _, ok := dstMap[tagID.String()]; ok {
					return true
				}
			}
		}
	}
	for tagID := range peerTags {
		if _, ok := dstMap[tagID.String()]; ok {
			if _, ok := srcMap["*"]; ok {
				return true
			}
			for tagID := range nodeTags {

				if _, ok := srcMap[tagID.String()]; ok {
					return true
				}
			}
		}
		if _, ok := srcMap[tagID.String()]; ok {
			if _, ok := dstMap["*"]; ok {
				return true
			}
			for tagID := range nodeTags {
				if _, ok := dstMap[tagID.String()]; ok {
					return true
				}
			}
		}
	}
	return false
}

var (
	CreateDefaultTags = func(ctx context.Context, netID schema.NetworkID) {}

	DeleteAllNetworkTags = func(ctx context.Context, networkID schema.NetworkID) {}

	IsUserAllowedToCommunicate = func(ctx context.Context, userName string, peer models.Node) (bool, []models.Acl) {
		return false, []models.Acl{}
	}

	RemoveUserFromAclPolicy = func(ctx context.Context, userName string) {}

	EnsureDefaultUserGroupNetworkPolicies = func(ctx context.Context, old, new *schema.UserGroup) error {
		return nil
	}

	GetGroupNetworksMap = func(ctx context.Context, group *schema.UserGroup) (map[schema.NetworkID]schema.Network, error) {
		return nil, nil
	}
)

var (
	aclCacheMap         sync.Map
	aclCacheFullyLoaded sync.Map
)

func getTenantAclCache(tenantID string) *sync.Map {
	v, _ := aclCacheMap.LoadOrStore(tenantID, &sync.Map{})
	return v.(*sync.Map)
}

func getTenantAclCacheLoaded(tenantID string) *atomic.Bool {
	v, _ := aclCacheFullyLoaded.LoadOrStore(tenantID, &atomic.Bool{})
	return v.(*atomic.Bool)
}

func MigrateAclPolicies(ctx context.Context) {
	acls := ListAcls(ctx)
	for _, acl := range acls {
		if acl.Proto.String() == "" {
			acl.Proto = schema.ALL
			acl.ServiceType = models.Any
			acl.Port = []string{}
			UpsertAcl(ctx, acl)
		}
		if !servercfg.IsPro {
			// Keep user policies unidirectional; only force device policies to bi on CE.
			if acl.RuleType == schema.DevicePolicy && acl.IsNetworkAccess() &&
				acl.AllowedDirection == schema.TrafficDirectionUni {
				acl.AllowedDirection = schema.TrafficDirectionBi
				UpsertAcl(ctx, acl)
			}
		}
	}

}

func IsNodeAllowedToCommunicateWithAllRsrcs(ctx context.Context, node models.Node) bool {
	// Resource policies, including the default allow-all, never grant access to
	// a user device. Its owner's user policies decide.
	if IsUserOwnedDevice(&node) {
		return false
	}
	// check default policy if all allowed return true
	defaultPolicy, err := GetDefaultPolicy(ctx, schema.NetworkID(node.Network), schema.DevicePolicy)
	if err == nil {
		if defaultPolicy.Enabled {
			return true
		}
	}
	var nodeId string
	if node.IsStatic {
		nodeId = node.StaticNode.ClientID
		node = models.ConvertToStaticNode(node.StaticNode)
	} else {
		nodeId = node.ID.String()
	}
	var nodeTags map[models.TagID]struct{}
	if node.Mutex != nil {
		node.Mutex.Lock()
		nodeTags = maps.Clone(node.Tags)
		node.Mutex.Unlock()
	} else {
		nodeTags = maps.Clone(node.Tags)
	}
	if nodeTags == nil {
		nodeTags = make(map[models.TagID]struct{})
	}
	nodeTags[models.TagID(node.ID.String())] = struct{}{}
	nodeTags["*"] = struct{}{}
	nodeTags[models.TagID(nodeId)] = struct{}{}
	if !servercfg.IsPro && node.IsGw {
		node.Tags[models.TagID(fmt.Sprintf("%s.%s", node.Network, models.GwTagName))] = struct{}{}
	}
	// list device policies
	policies := ListNetworkAccessDevicePolicies(ctx, schema.NetworkID(node.Network))
	srcMap := make(map[string]struct{})
	dstMap := make(map[string]struct{})
	defer func() {
		srcMap = nil
		dstMap = nil
	}()
	if CheckIfAnyPolicyisUniDirectional(node, policies) {
		return false
	}
	for _, policy := range policies {
		if !policy.Enabled {
			continue
		}
		srcMap = ConvAclTagToValueMap(policy.Src)
		dstMap = ConvAclTagToValueMap(policy.Dst)
		_, srcAll := srcMap["*"]
		_, dstAll := dstMap["*"]

		for tagID := range nodeTags {
			if srcAll {
				if _, ok := dstMap[tagID.String()]; ok {
					return true
				}
			}
			if dstAll {
				if _, ok := srcMap[tagID.String()]; ok {
					return true
				}
			}
		}
	}
	return false
}

// IsNodeAllowedToCommunicate - check node is allowed to communicate with the peer // ADD ALLOWED DIRECTION - 0 => node -> peer, 1 => peer-> node,
func IsNodeAllowedToCommunicate(ctx context.Context, node, peer models.Node, checkDefaultPolicy bool) (bool, []models.Acl) {
	var nodeId, peerId string
	// if peer.IsFailOver && node.FailedOverBy != uuid.Nil && node.FailedOverBy == peer.ID {
	// 	return true, []models.Acl{}
	// }
	// if node.IsFailOver && peer.FailedOverBy != uuid.Nil && peer.FailedOverBy == node.ID {
	// 	return true, []models.Acl{}
	// }
	// if node.IsGw && peer.IsRelayed && peer.RelayedBy == node.ID.String() {
	// 	return true, []models.Acl{}
	// }
	// if peer.IsGw && node.IsRelayed && node.RelayedBy == peer.ID.String() {
	// 	return true, []models.Acl{}
	// }
	if node.IsStatic {
		nodeId = node.StaticNode.ClientID
		node = models.ConvertToStaticNode(node.StaticNode)
	} else {
		nodeId = node.ID.String()
	}
	if peer.IsStatic {
		peerId = peer.StaticNode.ClientID
		peer = models.ConvertToStaticNode(peer.StaticNode)
	} else {
		peerId = peer.ID.String()
	}

	var nodeTags, peerTags map[models.TagID]struct{}
	if node.Mutex != nil {
		node.Mutex.Lock()
		nodeTags = maps.Clone(node.Tags)
		node.Mutex.Unlock()
	} else {
		nodeTags = node.Tags
	}
	if peer.Mutex != nil {
		peer.Mutex.Lock()
		peerTags = maps.Clone(peer.Tags)
		peer.Mutex.Unlock()
	} else {
		peerTags = peer.Tags
	}
	if nodeTags == nil {
		nodeTags = make(map[models.TagID]struct{})
	}
	if peerTags == nil {
		peerTags = make(map[models.TagID]struct{})
	}
	nodeTags[models.TagID(nodeId)] = struct{}{}
	peerTags[models.TagID(peerId)] = struct{}{}
	if checkDefaultPolicy {
		// check default policy if all allowed return true
		defaultPolicy, err := GetDefaultPolicy(ctx, schema.NetworkID(node.Network), schema.DevicePolicy)
		if err == nil {
			if defaultPolicy.Enabled {
				return true, []models.Acl{defaultPolicy}
			}
		}
	}
	allowedPolicies := []models.Acl{}
	defer func() {
		allowedPolicies = UniquePolicies(allowedPolicies)
	}()
	// list device policies
	policies := ListNetworkAccessDevicePolicies(ctx, schema.NetworkID(peer.Network))
	srcMap := make(map[string]struct{})
	dstMap := make(map[string]struct{})
	defer func() {
		srcMap = nil
		dstMap = nil
	}()
	for _, policy := range policies {
		if !policy.Enabled {
			continue
		}
		allowed := false
		if IsEgressRoutingPolicyAllowedForNodes(policy, node, peer) {
			allowedPolicies = append(allowedPolicies, policy)
			continue
		}
		srcMap = ConvAclTagToValueMap(policy.Src)
		dstMap = ConvAclTagToValueMap(policy.Dst)
		for _, dst := range policy.Dst {
			if dst.ID == schema.EgressID {
				e := schema.Egress{ID: dst.Value}
				err := e.Get(ctx)
				if err == nil && e.Status {
					for nodeID := range e.Nodes {
						dstMap[nodeID] = struct{}{}
					}
				}
			}
		}
		_, srcAll := srcMap["*"]
		_, dstAll := dstMap["*"]
		if policy.AllowedDirection == schema.TrafficDirectionBi {
			if _, ok := srcMap[nodeId]; ok || srcAll {
				if _, ok := dstMap[peerId]; ok || dstAll {
					allowedPolicies = append(allowedPolicies, policy)
					continue
				}

			}
			if _, ok := dstMap[nodeId]; ok || dstAll {
				if _, ok := srcMap[peerId]; ok || srcAll {
					allowedPolicies = append(allowedPolicies, policy)
					continue
				}
			}
		}
		if _, ok := dstMap[peerId]; ok || dstAll {
			if _, ok := srcMap[nodeId]; ok || srcAll {
				allowedPolicies = append(allowedPolicies, policy)
				continue
			}
		}
		if policy.AllowedDirection == schema.TrafficDirectionBi {

			for tagID := range nodeTags {

				if _, ok := dstMap[tagID.String()]; ok || dstAll {
					if srcAll {
						allowed = true
						break
					}
					for tagID := range peerTags {
						if _, ok := srcMap[tagID.String()]; ok {
							allowed = true
							break
						}
					}
				}
				if allowed {
					allowedPolicies = append(allowedPolicies, policy)
					break
				}
				if _, ok := srcMap[tagID.String()]; ok || srcAll {
					if dstAll {
						allowed = true
						break
					}
					for tagID := range peerTags {
						if _, ok := dstMap[tagID.String()]; ok {
							allowed = true
							break
						}
					}
				}
				if allowed {
					break
				}
			}
			if allowed {
				allowedPolicies = append(allowedPolicies, policy)
				continue
			}
		}
		for tagID := range peerTags {
			if _, ok := dstMap[tagID.String()]; ok || dstAll {
				if srcAll {
					allowed = true
					break
				}
				for tagID := range nodeTags {
					if _, ok := srcMap[tagID.String()]; ok {
						allowed = true
						break
					}
				}
			}
			if allowed {
				break
			}
		}
		if allowed {
			allowedPolicies = append(allowedPolicies, policy)
		}
	}

	if len(allowedPolicies) > 0 {
		return true, allowedPolicies
	}
	return false, allowedPolicies
}

// GetDefaultPolicy - fetches default policy in the network by ruleType
func GetDefaultPolicy(ctx context.Context, netID schema.NetworkID, ruleType models.AclPolicyType) (models.Acl, error) {
	aclID := "all-users"
	if ruleType == schema.DevicePolicy {
		aclID = "all-nodes"
	}
	acl, err := GetAcl(ctx, fmt.Sprintf("%s.%s", netID, aclID))
	if err != nil {
		return models.Acl{}, errors.New("default rule not found")
	}
	if acl.Enabled {
		return acl, nil
	}
	// check if there are any custom all policies
	srcMap := make(map[string]struct{})
	dstMap := make(map[string]struct{})
	defer func() {
		srcMap = nil
		dstMap = nil
	}()
	policies := ListNetworkAccessAcls(ctx, netID)
	for _, policy := range policies {
		if !policy.Enabled {
			continue
		}
		if policy.RuleType == ruleType {
			dstMap = ConvAclTagToValueMap(policy.Dst)
			srcMap = ConvAclTagToValueMap(policy.Src)
			if _, ok := srcMap["*"]; ok {
				if _, ok := dstMap["*"]; ok {
					return policy, nil
				}
			}
		}

	}

	return acl, nil
}

// ListAclsByNetwork lists all acl policies in network
func ListAclsByNetwork(ctx context.Context, netID schema.NetworkID) ([]models.Acl, error) {
	allAcls := ListAcls(ctx)
	var netAcls []models.Acl
	for _, acl := range allAcls {
		if acl.NetworkID == netID {
			netAcls = append(netAcls, acl)
		}
	}
	return netAcls, nil
}

func ListEgressAcls(ctx context.Context, egressID string) ([]models.Acl, error) {
	acls := ListAcls(ctx)
	var egressAcls []models.Acl
	for _, acl := range acls {
		for _, dst := range acl.Dst {
			if dst.ID == schema.EgressID && dst.Value == egressID {
				egressAcls = append(egressAcls, acl)
			}
		}
	}

	return egressAcls, nil
}

// ListNetworkAccessAcls lists the network access policies in a network.
func ListNetworkAccessAcls(ctx context.Context, netID schema.NetworkID) []models.Acl {
	allAcls, _ := ListAclsByNetwork(ctx, netID)
	var acls []models.Acl
	for _, acl := range allAcls {
		if acl.IsNetworkAccess() {
			acls = append(acls, acl)
		}
	}
	return acls
}

// ListManagedAccessAcls lists the managed access policies in a network.
func ListManagedAccessAcls(ctx context.Context, netID schema.NetworkID) []models.Acl {
	allAcls, _ := ListAclsByNetwork(ctx, netID)
	var acls []models.Acl
	for _, acl := range allAcls {
		if acl.IsManagedAccess() {
			acls = append(acls, acl)
		}
	}
	return acls
}

// ListNetworkAccessDevicePolicies - lists all network access device policies in a network
func ListNetworkAccessDevicePolicies(ctx context.Context, netID schema.NetworkID) []models.Acl {
	allAcls := ListAcls(ctx)
	var deviceAcls []models.Acl
	for _, acl := range allAcls {
		if acl.NetworkID == netID && acl.IsNetworkAccess() && acl.RuleType == schema.DevicePolicy {
			deviceAcls = append(deviceAcls, acl)
		}
	}
	return deviceAcls
}

// ListNetworkAccessUserPolicies - lists all network access user policies in a network
func ListNetworkAccessUserPolicies(ctx context.Context, netID schema.NetworkID) []models.Acl {
	allAcls := ListAcls(ctx)
	var userAcls []models.Acl
	for _, acl := range allAcls {
		if acl.NetworkID == netID && acl.IsNetworkAccess() && acl.RuleType == schema.UserPolicy {
			userAcls = append(userAcls, acl)
		}
	}
	return userAcls
}

func ConvAclTagToValueMap(acltags []models.AclPolicyTag) map[string]struct{} {
	aclValueMap := make(map[string]struct{})
	for _, aclTagI := range acltags {
		aclValueMap[aclTagI.Value] = struct{}{}
	}
	return aclValueMap
}

func UniqueAclPolicyTags(tags []models.AclPolicyTag) []models.AclPolicyTag {
	seen := make(map[string]bool)
	var result []models.AclPolicyTag

	for _, tag := range tags {
		key := fmt.Sprintf("%v-%s", tag.ID, tag.Value)
		if !seen[key] {
			seen[key] = true
			result = append(result, tag)
		}
	}
	return result
}

// UpdateAcl - updates allowed fields on acls and commits to DB
func UpdateAcl(ctx context.Context, newAcl, acl models.Acl) error {
	if acl.IsManagedAccess() {
		acl.Name = newAcl.Name
		acl.Src = newAcl.Src
		acl.Dst = newAcl.Dst
		acl.SSHUsers = newAcl.SSHUsers
	} else if !acl.Default {
		acl.Name = newAcl.Name
		acl.Src = newAcl.Src
		acl.Dst = newAcl.Dst
		acl.AllowedDirection = newAcl.AllowedDirection
		acl.Port = newAcl.Port
		acl.Proto = newAcl.Proto
		acl.ServiceType = newAcl.ServiceType
	}
	if newAcl.ServiceType == models.Any {
		acl.Port = []string{}
		acl.Proto = schema.ALL
	}
	acl.Enabled = newAcl.Enabled
	r := &schema.AclRecord{
		Slug:      acl.ID,
		TenantID:  scope.ID(ctx),
		NetworkID: acl.NetworkID.String(),
		Value:     datatypes.NewJSONType(acl),
	}
	err := r.Upsert(ctx)
	if err == nil && servercfg.CacheEnabled() {
		storeAclInCache(ctx, acl)
	}
	return err
}

// UpsertAcl - upserts acl
func UpsertAcl(ctx context.Context, acl models.Acl) error {
	r := &schema.AclRecord{Slug: acl.ID, Value: datatypes.NewJSONType(acl)}
	err := r.Upsert(ctx)
	if err == nil && servercfg.CacheEnabled() {
		storeAclInCache(ctx, acl)
	}
	return err
}

// DeleteAcl - deletes acl policy
func DeleteAcl(ctx context.Context, a models.Acl) error {
	err := (&schema.AclRecord{Slug: a.ID}).Delete(ctx)
	if err == nil && servercfg.CacheEnabled() {
		removeAclFromCache(ctx, a)
	}
	return err
}

func ListAcls(ctx context.Context) (acls []models.Acl) {
	if servercfg.CacheEnabled() && getTenantAclCacheLoaded(scope.ID(ctx)).Load() {
		return listAclFromCache(ctx)
	}

	aclRecords, err := (&schema.AclRecord{}).List(ctx)
	if err != nil {
		return []models.Acl{}
	}
	if servercfg.CacheEnabled() {
		resetAclCacheLocked(ctx)
	}
	for _, r := range aclRecords {
		acl := r.Value.Data()
		if !servercfg.IsPro {
			// CE still hides custom-tag device policies; user policies are allowed.
			if acl.RuleType != schema.UserPolicy {
				skip := false
				for _, srcI := range acl.Src {
					if srcI.ID == schema.NodeTagID && (srcI.Value != "*" && srcI.Value != fmt.Sprintf("%s.%s", acl.NetworkID.String(), models.GwTagName)) {
						skip = true
						break
					}
				}
				if skip {
					continue
				}
				for _, dstI := range acl.Dst {
					if dstI.ID == schema.NodeTagID && (dstI.Value != "*" && dstI.Value != fmt.Sprintf("%s.%s", acl.NetworkID.String(), models.GwTagName)) {
						skip = true
						break
					}
				}
				if skip {
					continue
				}
			}
		}
		acls = append(acls, acl)
		if servercfg.CacheEnabled() {
			storeAclInCache(ctx, acl)
		}
	}
	if servercfg.CacheEnabled() {
		getTenantAclCacheLoaded(scope.ID(ctx)).Store(true)
	}
	return
}

func UniquePolicies(items []models.Acl) []models.Acl {
	if len(items) == 0 {
		return items
	}
	seen := make(map[string]bool)
	var result []models.Acl
	for _, item := range items {
		if !seen[item.ID] {
			seen[item.ID] = true
			result = append(result, item)
		}
	}

	return result
}

// DeleteNetworkPolicies - deletes all default network acl policies
func DeleteNetworkPolicies(ctx context.Context, netId schema.NetworkID) {
	acls, _ := ListAclsByNetwork(ctx, netId)
	for _, acl := range acls {
		if acl.NetworkID == netId {
			DeleteAcl(ctx, acl)
		}
	}
}

// SortTagEntrys - Sorts slice of Tag entries by their id
func SortAclEntrys(acls []models.Acl) {
	sort.Slice(acls, func(i, j int) bool {
		return acls[i].Name < acls[j].Name
	})
}

// PopulateAclPolicyTagNames resolves human-readable names for ACL policy tags
func PopulateAclPolicyTagNames(ctx context.Context, acls []models.Acl) {
	for i := range acls {
		populateTagNames(ctx, acls[i].Src)
		populateTagNames(ctx, acls[i].Dst)
	}
}

func populateTagNames(ctx context.Context, tags []models.AclPolicyTag) {
	for i := range tags {
		tag := &tags[i]
		if tag.Value == "" || tag.Value == "*" {
			tag.Name = tag.Value
			continue
		}
		switch tag.ID {
		case schema.UserAclID:
			tag.Name = tag.Value
		case schema.UserGroupAclID:
			grp, err := GetUserGroup(ctx, schema.UserGroupID(tag.Value))
			if err == nil {
				tag.Name = grp.Name
			} else {
				tag.Name = tag.Value
			}
		case schema.NodeTagID:
			tag.Name = tag.Value
		case schema.NodeID:
			node := &schema.Node{
				ID: tag.Value,
			}
			err := node.Get(ctx, dbtypes.WithPreloads("Host"))
			if err != nil {
				tag.Name = tag.Value
			} else if node.Host != nil {
				tag.Name = node.Host.Name
			}
		case schema.EgressID:
			egress := schema.Egress{
				ID: tag.Value,
			}
			err := egress.Get(ctx)
			if err != nil {
				tag.Name = tag.Value
			} else {
				tag.Name = egress.Name
			}
		case schema.EgressRange:
			tag.Name = tag.Value
		default:
			tag.Name = tag.Value
		}
	}
}

// ValidateCreateAclReq - validates create req for acl
func ValidateCreateAclReq(ctx context.Context, req models.Acl) error {
	// check if acl network exists
	err := (&schema.Network{Name: req.NetworkID.String()}).Get(ctx)
	if err != nil {
		return errors.New("failed to get network details for " + req.NetworkID.String())
	}
	// err = CheckIDSyntax(req.Name)
	// if err != nil {
	// 	return err
	// }
	for _, src := range req.Src {
		if src.ID == schema.UserGroupAclID {
			userGroup, err := GetUserGroup(ctx, schema.UserGroupID(src.Value))
			if err != nil {
				return err
			}

			_, ok := userGroup.NetworkRoles.Data()[schema.AllNetworks]
			if ok {
				continue
			}

			_, ok = userGroup.NetworkRoles.Data()[req.NetworkID]
			if !ok {
				return fmt.Errorf("user group %s does not have access to network %s", src.Value, req.NetworkID)
			}
		}
	}
	return nil
}

func listAclFromCache(ctx context.Context) (acls []models.Acl) {
	tenantCache := getTenantAclCache(scope.ID(ctx))
	tenantCache.Range(func(_, v any) bool {
		acls = append(acls, v.(models.Acl))
		return true
	})
	return
}

func resetAclCacheLocked(ctx context.Context) {
	tenantID := scope.ID(ctx)
	aclCacheMap.Store(tenantID, &sync.Map{})
	getTenantAclCacheLoaded(tenantID).Store(false)
}

func storeAclInCache(ctx context.Context, a models.Acl) {
	getTenantAclCache(scope.ID(ctx)).Store(a.ID, a)
}

func removeAclFromCache(ctx context.Context, a models.Acl) {
	getTenantAclCache(scope.ID(ctx)).Delete(a.ID)
}

func getAclFromCache(ctx context.Context, aID string) (a models.Acl, ok bool) {
	v, ok := getTenantAclCache(scope.ID(ctx)).Load(aID)
	if !ok {
		return a, false
	}
	return v.(models.Acl), true
}

// InsertAcl - creates acl policy
func InsertAcl(ctx context.Context, a models.Acl) error {
	if a.AccessType == "" {
		a.AccessType = schema.NetworkAccess
	}
	r := &schema.AclRecord{Slug: a.ID, Value: datatypes.NewJSONType(a)}
	err := r.Upsert(ctx)
	if err == nil && servercfg.CacheEnabled() {
		storeAclInCache(ctx, a)
	}
	return err
}

// GetAcl - gets acl info by id
func GetAcl(ctx context.Context, aID string) (models.Acl, error) {
	a := models.Acl{}
	if servercfg.CacheEnabled() {
		var ok bool
		a, ok = getAclFromCache(ctx, aID)
		if ok {
			return a, nil
		}
	}
	r := &schema.AclRecord{Slug: aID}
	if err := r.Get(ctx); err != nil {
		return a, err
	}
	a = r.Value.Data()
	if servercfg.CacheEnabled() {
		storeAclInCache(ctx, a)
	}
	return a, nil
}

// IsAclExists - checks if acl exists
func IsAclExists(ctx context.Context, aclID string) bool {
	_, err := GetAcl(ctx, aclID)
	return err == nil
}

// RenameExtClientInAclPolicies updates the policies of the network that refer
// to the ext client by its old name to refer to it by its new name.
func RenameExtClientInAclPolicies(ctx context.Context, network, oldName, newName string) error {
	acls, err := ListAclsByNetwork(ctx, schema.NetworkID(network))
	if err != nil {
		return err
	}
	for _, acl := range acls {
		// copy the tags, the policies can be shared with the acl cache.
		acl.Src = append([]models.AclPolicyTag(nil), acl.Src...)
		acl.Dst = append([]models.AclPolicyTag(nil), acl.Dst...)
		update := false
		for _, tags := range [][]models.AclPolicyTag{acl.Src, acl.Dst} {
			for i := range tags {
				if tags[i].ID == schema.NodeID && tags[i].Value == oldName {
					tags[i].Value = newName
					update = true
				}
			}
		}
		if !update {
			continue
		}
		if err := UpsertAcl(ctx, acl); err != nil {
			return err
		}
	}
	return nil
}

func RemoveNodeFromAclPolicy(ctx context.Context, node models.Node) {
	var nodeID string
	if node.IsStatic {
		nodeID = node.StaticNode.ClientID
	} else {
		nodeID = node.ID.String()
	}
	acls, _ := ListAclsByNetwork(ctx, schema.NetworkID(node.Network))
	for _, acl := range acls {
		delete := false
		update := false
		if acl.RuleType == schema.DevicePolicy {
			for i := len(acl.Src) - 1; i >= 0; i-- {
				if acl.Src[i].ID == schema.NodeID && acl.Src[i].Value == nodeID {
					if len(acl.Src) == 1 {
						// delete policy
						delete = true
						break
					} else {
						acl.Src = append(acl.Src[:i], acl.Src[i+1:]...)
						update = true
					}
				}
			}
			if delete {
				DeleteAcl(ctx, acl)
				continue
			}
			for i := len(acl.Dst) - 1; i >= 0; i-- {
				if acl.Dst[i].ID == schema.NodeID && acl.Dst[i].Value == nodeID {
					if len(acl.Dst) == 1 {
						// delete policy
						delete = true
						break
					} else {
						acl.Dst = append(acl.Dst[:i], acl.Dst[i+1:]...)
						update = true
					}
				}
			}
			if delete {
				DeleteAcl(ctx, acl)
				continue
			}
			if update {
				UpsertAcl(ctx, acl)
			}

		}
		if acl.RuleType == schema.UserPolicy {
			for i := len(acl.Dst) - 1; i >= 0; i-- {
				if acl.Dst[i].ID == schema.NodeID && acl.Dst[i].Value == nodeID {
					if len(acl.Dst) == 1 {
						// delete policy
						delete = true
						break
					} else {
						acl.Dst = append(acl.Dst[:i], acl.Dst[i+1:]...)
						update = true
					}
				}
			}
			if delete {
				DeleteAcl(ctx, acl)
				continue
			}
			if update {
				UpsertAcl(ctx, acl)
			}
		}
	}
}

// CreateDefaultAclNetworkPolicies - create default acl network policies
func CreateDefaultAclNetworkPolicies(ctx context.Context, netID schema.NetworkID) {
	if netID.String() == "" {
		return
	}
	_, _ = ListAclsByNetwork(ctx, netID)
	if !IsAclExists(ctx, fmt.Sprintf("%s.%s", netID, "all-nodes")) {
		defaultDeviceAcl := models.Acl{
			ID:          fmt.Sprintf("%s.%s", netID, "all-nodes"),
			Name:        "All Nodes",
			MetaData:    "This Policy allows all nodes in the network to communicate with each other",
			Default:     true,
			NetworkID:   netID,
			Proto:       schema.ALL,
			ServiceType: models.Any,
			Port:        []string{},
			RuleType:    schema.DevicePolicy,
			Src: []models.AclPolicyTag{
				{
					ID:    schema.NodeTagID,
					Value: "*",
				}},
			Dst: []models.AclPolicyTag{
				{
					ID:    schema.NodeTagID,
					Value: "*",
				}},
			AllowedDirection: schema.TrafficDirectionBi,
			Enabled:          true,
			CreatedBy:        "auto",
			CreatedAt:        time.Now().UTC(),
		}
		InsertAcl(ctx, defaultDeviceAcl)
	}

	if !IsAclExists(ctx, fmt.Sprintf("%s.%s", netID, "all-gateways")) {
		defaultUserAcl := models.Acl{
			ID:          fmt.Sprintf("%s.%s", netID, "all-gateways"),
			Default:     true,
			Name:        "All Gateways",
			NetworkID:   netID,
			Proto:       schema.ALL,
			ServiceType: models.Any,
			Port:        []string{},
			RuleType:    schema.DevicePolicy,
			Src: []models.AclPolicyTag{
				{
					ID:    schema.NodeTagID,
					Value: fmt.Sprintf("%s.%s", netID, models.GwTagName),
				},
			},
			Dst: []models.AclPolicyTag{
				{
					ID:    schema.NodeTagID,
					Value: "*",
				},
			},
			AllowedDirection: schema.TrafficDirectionBi,
			Enabled:          true,
			CreatedBy:        "auto",
			CreatedAt:        time.Now().UTC(),
		}
		InsertAcl(ctx, defaultUserAcl)
	}
	CreateDefaultUserPolicies(ctx, netID)
}

func getTagMapWithNodesByNetwork(ctx context.Context, netID schema.NetworkID, withStaticNodes bool) map[models.TagID][]models.Node {
	nodes, _ := GetNetworkNodes(ctx, netID.String())
	return getTagMapWithNetworkNodes(ctx, netID, nodes, withStaticNodes)
}

// getTagMapWithNetworkNodes builds the tag map from the network's nodes the caller
// already loaded.
func getTagMapWithNetworkNodes(ctx context.Context, netID schema.NetworkID, nodes []models.Node, withStaticNodes bool) (tagNodesMap map[models.TagID][]models.Node) {
	tagNodesMap = make(map[models.TagID][]models.Node)
	netGwTag := models.TagID(fmt.Sprintf("%s.%s", netID.String(), models.GwTagName))
	for _, nodeI := range nodes {
		tagNodesMap[models.TagID(nodeI.ID.String())] = append(tagNodesMap[models.TagID(nodeI.ID.String())], nodeI)
		if nodeI.IsGw {
			tagNodesMap[netGwTag] = append(tagNodesMap[netGwTag], nodeI)
		}
	}
	tagNodesMap["*"] = NodesForAllResourcesTag(nodes)
	if !withStaticNodes {
		return
	}
	return addTagMapWithStaticNodes(ctx, netID, tagNodesMap)
}

func addTagMapWithStaticNodes(ctx context.Context, netID schema.NetworkID,
	tagNodesMap map[models.TagID][]models.Node) map[models.TagID][]models.Node {
	extclients, err := GetNetworkExtClients(ctx, netID.String())
	if err != nil {
		return tagNodesMap
	}
	for _, extclient := range extclients {
		if extclient.RemoteAccessClientID != "" {
			continue
		}
		IndexNonRACExtClientInTagMap(tagNodesMap, extclient)
	}
	return tagNodesMap
}
