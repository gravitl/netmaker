package logic

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strings"
	"time"

	validator "github.com/go-playground/validator/v10"
	"github.com/google/uuid"
	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/logger"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
	"github.com/gravitl/netmaker/servercfg"
	"gorm.io/gorm"
)

const (
	GooglePublicNameserverName = "Google Public DNS"
)

var (
	invalidDNSChars = regexp.MustCompile(`[^a-zA-Z0-9-]+`)
	multipleHyphens = regexp.MustCompile(`-+`)
)

func ToDNSLabel(input string) string {
	s := strings.TrimSpace(input)

	// Replace anything that isn't explicitly DNS-safe.
	s = invalidDNSChars.ReplaceAllString(s, "-")

	// Collapse repeated hyphens.
	s = multipleHyphens.ReplaceAllString(s, "-")

	// DNS labels cannot begin or end with '-'.
	s = strings.Trim(s, "-")

	// A DNS label is limited to 63 octets.
	if len(s) > 63 {
		s = s[:63]
		s = strings.TrimRight(s, "-")
	}

	return s
}

var GetNameserversForNode = getNameserversForNode
var GetNameserversForHost = getNameserversForHost

// ErrLastEnabledFallback is returned when an update or delete would leave a
// network with no enabled fallback nameserver. At least one is required for
// exit-node / catch-all DNS resolution.
var ErrLastEnabledFallback = errors.New("at least one fallback nameserver should be enabled")
var ValidateNameserverReq = validateNameserverReq

type GlobalNs struct {
	ID  string   `json:"id"`
	IPs []string `json:"ips"`
}

var GlobalNsList = map[string]GlobalNs{
	"Google": {
		ID: "Google",
		IPs: []string{
			"8.8.8.8",
			"8.8.4.4",
			"2001:4860:4860::8888",
			"2001:4860:4860::8844",
		},
	},
	"Cloudflare": {
		ID: "Cloudflare",
		IPs: []string{
			"1.1.1.1",
			"1.0.0.1",
			"2606:4700:4700::1111",
			"2606:4700:4700::1001",
		},
	},
	"Quad9": {
		ID: "Quad9",
		IPs: []string{
			"9.9.9.9",
			"149.112.112.112",
			"2620:fe::fe",
			"2620:fe::9",
		},
	},
}

func CreateFallbackNameserver(network *schema.Network) error {
	ctx := scope.WithContext(db.WithContext(context.TODO()), scope.TenantScope, network.TenantID)
	nameservers, err := (&schema.Nameserver{
		NetworkID: network.Name,
	}).ListByNetwork(ctx)
	if err != nil {
		return err
	}

	for _, ns := range nameservers {
		if ns.Default && ns.Name == GooglePublicNameserverName {
			return backfillFallbackNameserverAllUsers(ctx, &ns)
		}
	}

	ns := schema.Nameserver{
		ID:        uuid.NewString(),
		TenantID:  network.TenantID,
		Name:      GooglePublicNameserverName,
		NetworkID: network.Name,
		Default:   true,
		Fallback:  true,
		Servers: []string{
			"8.8.8.8",
			"8.8.4.4",
			"2001:4860:4860::8888",
			"2001:4860:4860::8844",
		},
		Tags: map[string]any{
			"*": "",
		},
		Users: map[string]any{
			"*": "",
		},
		Status:    true,
		CreatedBy: "auto",
		CreatedAt: time.Now().UTC(),
	}
	return ns.Create(ctx)
}

// backfillFallbackNameserverAllUsers adds Users["*"] to a fallback created
// before the user selector existed. Those rows targeted everyone through
// Tags["*"] only, so user devices lose the nameserver after upgrade.
// A non-empty Users map is an explicit assignment and is left unchanged.
func backfillFallbackNameserverAllUsers(ctx context.Context, ns *schema.Nameserver) error {
	if !fallbackNameserverNeedsAllUsers(ns) {
		return nil
	}
	if ns.Users == nil {
		ns.Users = map[string]any{}
	}
	ns.Users["*"] = ""
	return ns.Update(ctx)
}

// fallbackNameserverNeedsAllUsers reports whether the default Google fallback
// still has only the old all-resources tag and no user targets.
func fallbackNameserverNeedsAllUsers(ns *schema.Nameserver) bool {
	if ns == nil || !ns.Default || !ns.Fallback || ns.Name != GooglePublicNameserverName {
		return false
	}
	if _, ok := ns.Tags["*"]; !ok {
		return false
	}
	if _, ok := ns.Users["*"]; ok || len(ns.Users) > 0 {
		return false
	}
	return true
}

// networkHasOtherEnabledFallback reports whether the network has an enabled
// fallback nameserver other than excludeID.
func networkHasOtherEnabledFallback(list []schema.Nameserver, excludeID string) bool {
	for i := range list {
		ns := &list[i]
		if ns.ID == excludeID {
			continue
		}
		if ns.Fallback && ns.Status {
			return true
		}
	}
	return false
}

// wouldLoseLastEnabledFallback reports whether current is an enabled fallback
// that update would stop being one, with no other enabled fallback remaining.
func wouldLoseLastEnabledFallback(current, update *schema.Nameserver, hasOther bool) bool {
	if current == nil || update == nil {
		return false
	}
	wasEnabledFallback := current.Status && current.Fallback
	willBeFallback := update.Fallback
	if current.Default {
		willBeFallback = current.Fallback
	}
	willBeEnabledFallback := update.Status && willBeFallback
	return wasEnabledFallback && !willBeEnabledFallback && !hasOther
}

// EnsureEnabledFallbackRemains rejects disabling or unsetting Fallback on the
// last enabled fallback nameserver in the network. Default nameservers keep
// their Fallback flag; only Status can change for them.
func EnsureEnabledFallbackRemains(ctx context.Context, current, update *schema.Nameserver) error {
	if current == nil || update == nil {
		return nil
	}
	list, err := (&schema.Nameserver{NetworkID: current.NetworkID}).ListByNetwork(ctx)
	if err != nil {
		return err
	}
	if wouldLoseLastEnabledFallback(current, update, networkHasOtherEnabledFallback(list, current.ID)) {
		return ErrLastEnabledFallback
	}
	return nil
}

// EnsureEnabledFallbackOnDelete rejects deleting the last enabled fallback
// nameserver in the network.
func EnsureEnabledFallbackOnDelete(ctx context.Context, ns *schema.Nameserver) error {
	if ns == nil || !ns.Status || !ns.Fallback {
		return nil
	}
	list, err := (&schema.Nameserver{NetworkID: ns.NetworkID}).ListByNetwork(ctx)
	if err != nil {
		return err
	}
	if !networkHasOtherEnabledFallback(list, ns.ID) {
		return ErrLastEnabledFallback
	}
	return nil
}

// GetDNS - gets the DNS of a current network
func GetDNS(ctx context.Context, network string) ([]models.DNSEntry, error) {

	dns, err := GetNodeDNS(ctx, network)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return dns, err
	}
	customdns, err := GetCustomDNS(ctx, network)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return dns, err
	}

	dns = append(dns, customdns...)
	return dns, nil
}

func EgressDNs(ctx context.Context, network string) (entries []models.DNSEntry) {
	egs, _ := (&schema.Egress{
		Network: network,
	}).ListByNetwork(ctx)
	for _, egI := range egs {
		if !egI.Status {
			continue
		}
		if IsDomainBasedEgress(egI) && HasEgressDomainAns(egI) && !IsAppProxyEgress(egI) {
			for _, name := range ConfiguredDomainsForEgress(egI) {
				entry := models.DNSEntry{
					Name: name,
				}
				for _, domainAns := range DomainAnsForDomain(egI, name) {
					ip, _, err := net.ParseCIDR(domainAns)
					if err == nil {
						if ip.To4() != nil {
							entry.Address = ip.String()
						} else {
							entry.Address6 = ip.String()
						}
					}
				}
				entries = append(entries, entry)
			}
		}
	}
	return
}

// GetExtclientDNS - gets all extclients dns entries
func GetExtclientDNS(ctx context.Context) []models.DNSEntry {
	extclients, err := GetAllExtClients(ctx)
	if err != nil {
		return []models.DNSEntry{}
	}
	var dns []models.DNSEntry
	for _, extclient := range extclients {
		var entry = models.DNSEntry{}
		entry.Name = fmt.Sprintf("%s.%s", extclient.ClientID, extclient.Network)
		entry.Network = extclient.Network
		if extclient.Address != "" {
			entry.Address = extclient.Address
		}
		if extclient.Address6 != "" {
			entry.Address6 = extclient.Address6
		}
		dns = append(dns, entry)
	}
	return dns
}

// GetNodeDNS - gets the DNS of a network node
func GetNodeDNS(ctx context.Context, network string) ([]models.DNSEntry, error) {

	var dns []models.DNSEntry

	nodes, err := GetNetworkNodes(ctx, network)
	if err != nil {
		return dns, err
	}
	defaultDomain := GetDefaultDomain(ctx)
	for _, node := range nodes {
		if node.Network != network {
			continue
		}
		host := &schema.Host{
			ID: node.HostID,
		}
		err = host.Get(ctx)
		if err != nil {
			continue
		}
		if IsUserOwnedHost(host) {
			continue
		}
		var entry = models.DNSEntry{}
		if defaultDomain == "" {
			entry.Name = fmt.Sprintf("%s.%s", host.Name, network)
		} else {
			entry.Name = fmt.Sprintf("%s.%s.%s", host.Name, network, defaultDomain)
		}
		entry.Network = network
		if node.Address.IP != nil {
			entry.Address = node.Address.IP.String()
		}
		if node.Address6.IP != nil {
			entry.Address6 = node.Address6.IP.String()
		}
		entry.Type = schema.DNSEntryType_Node
		dns = append(dns, entry)
	}

	return dns, nil
}

func GetGwDNS(node *models.Node) string {
	if !servercfg.GetManageDNS() {
		return ""
	}
	h := &schema.Host{
		ID: node.HostID,
	}
	err := h.Get(db.WithContext(context.TODO()))
	if err != nil {
		return ""
	}
	if h.DNS != "yes" {
		return ""
	}
	dns := []string{}
	if node.Address.IP != nil {
		dns = append(dns, node.Address.IP.String())
	}
	if node.Address6.IP != nil {
		dns = append(dns, node.Address6.IP.String())
	}
	return strings.Join(dns, ",")

}

func SetDNSOnWgConfig(gwNode *models.Node, extclient *models.ExtClient) {
	if extclient.DNS != "" {
		return
	}
	extclient.DNS = GetGwDNS(gwNode)
}

// GetCustomDNS - gets the custom DNS of a network
func GetCustomDNS(ctx context.Context, network string) ([]models.DNSEntry, error) {
	var dns []models.DNSEntry
	_entries, err := (&schema.DNSEntry{Network: &schema.Network{Name: network}}).ListByNetwork(ctx)
	if err != nil {
		return dns, err
	}
	defaultDomain := GetDefaultDomain(ctx)
	for i := range _entries {
		entry := ConvertSchemaDNSEntryToModelsDNSEntry(&_entries[i])
		if defaultDomain != "" {
			entry.Name = fmt.Sprintf("%s.%s", entry.Name, defaultDomain)
		}
		dns = append(dns, entry)
	}
	return dns, nil
}

// DeleteNetworkDNS - deletes the custom dns entries of the network
func DeleteNetworkDNS(ctx context.Context, networkID string) error {
	return (&schema.DNSEntry{NetworkID: networkID}).DeleteByNetwork(ctx)
}

// GetAllDNS - gets all dns entries
func GetAllDNS(ctx context.Context) ([]models.DNSEntry, error) {
	var dns []models.DNSEntry
	networks, err := (&schema.Network{}).ListAll(ctx)
	if err != nil {
		return []models.DNSEntry{}, err
	}
	for _, net := range networks {
		netdns, err := GetDNS(ctx, net.Name)
		if err != nil {
			return []models.DNSEntry{}, nil
		}
		dns = append(dns, netdns...)
	}
	return dns, nil
}

// GetDNSEntryNum - gets which entry the dns was
func GetDNSEntryNum(ctx context.Context, domain string, network string) (int, error) {

	num := 0

	entries, err := GetDNS(ctx, network)
	if err != nil {
		return 0, err
	}

	for i := 0; i < len(entries); i++ {

		if domain == entries[i].Name {
			num++
		}
	}

	return num, nil
}

// SortDNSEntrys - Sorts slice of DNSEnteys by their Address alphabetically with numbers first
func SortDNSEntrys(unsortedDNSEntrys []models.DNSEntry) {
	sort.Slice(unsortedDNSEntrys, func(i, j int) bool {
		return unsortedDNSEntrys[i].Address < unsortedDNSEntrys[j].Address
	})
}

// IsNetworkNameValid - checks if a netid of a network uses valid characters
func IsDNSEntryValid(d string) bool {
	re := regexp.MustCompile(`^[A-Za-z0-9-.]+$`)
	return re.MatchString(d)
}

// ValidateDNSCreate - checks if an entry is valid
func ValidateDNSCreate(ctx context.Context, entry models.DNSEntry) error {
	if !IsDNSEntryValid(entry.Name) {
		return errors.New("invalid input. Only uppercase letters (A-Z), lowercase letters (a-z), numbers (0-9), minus sign (-) and dots (.) are allowed")
	}
	v := validator.New()

	_ = v.RegisterValidation("whitespace", func(f1 validator.FieldLevel) bool {
		match, _ := regexp.MatchString(`\s`, entry.Name)
		return !match
	})

	_ = v.RegisterValidation("name_unique", func(fl validator.FieldLevel) bool {
		num, err := GetDNSEntryNum(ctx, entry.Name, entry.Network)
		return err == nil && num == 0
	})

	_ = v.RegisterValidation("network_exists", func(fl validator.FieldLevel) bool {
		err := (&schema.Network{Name: entry.Network}).Get(ctx)
		return err == nil
	})

	err := v.Struct(entry)
	if err != nil {
		for _, e := range err.(validator.ValidationErrors) {
			logger.Log(1, e.Error())
		}
	}
	return err
}

// ValidateDNSUpdate - validates a DNS update
func ValidateDNSUpdate(ctx context.Context, change models.DNSEntry, entry models.DNSEntry) error {

	v := validator.New()

	_ = v.RegisterValidation("whitespace", func(f1 validator.FieldLevel) bool {
		match, _ := regexp.MatchString(`\s`, entry.Name)
		return !match
	})

	_ = v.RegisterValidation("name_unique", func(fl validator.FieldLevel) bool {
		//if name & net not changing name we are good
		if change.Name == entry.Name && change.Network == entry.Network {
			return true
		}
		num, err := GetDNSEntryNum(ctx, change.Name, change.Network)
		return err == nil && num == 0
	})
	_ = v.RegisterValidation("network_exists", func(fl validator.FieldLevel) bool {
		err := (&schema.Network{Name: change.Network}).Get(ctx)
		return err == nil
	})

	err := v.Struct(change)

	if err != nil {
		for _, e := range err.(validator.ValidationErrors) {
			logger.Log(1, e.Error())
		}
	}
	return err
}

// DeleteDNS - deletes a DNS entry, if it exists
func DeleteDNS(ctx context.Context, domain string, network string) error {
	_entry := &schema.DNSEntry{
		Name:    domain,
		Network: &schema.Network{Name: network},
	}
	if err := _entry.Get(ctx); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	if err := (&schema.DNSEntry{ID: _entry.ID}).Delete(ctx); err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return nil
}

// CreateDNS - creates a DNS entry, or updates it if it exists
func CreateDNS(ctx context.Context, entry models.DNSEntry) (models.DNSEntry, error) {
	entry.Type = schema.DNSEntryType_Custom
	_entry, err := ConvertModelsDNSEntryToSchemaDNSEntry(ctx, entry)
	if err != nil {
		return models.DNSEntry{}, err
	}
	existing := &schema.DNSEntry{NetworkID: _entry.NetworkID, Name: _entry.Name}
	if err := existing.Get(ctx); err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return models.DNSEntry{}, err
		}
		return entry, _entry.Create(ctx)
	}
	_entry.ID = existing.ID
	return entry, _entry.Update(ctx)
}

// ConvertSchemaDNSEntryToModelsDNSEntry - converts the custom dns entry, its
// Network must be set
func ConvertSchemaDNSEntryToModelsDNSEntry(_entry *schema.DNSEntry) models.DNSEntry {
	var network string
	if _entry.Network != nil {
		network = _entry.Network.Name
	}
	return models.DNSEntry{
		Type:     schema.DNSEntryType_Custom,
		Address:  _entry.Address,
		Address6: _entry.Address6,
		Name:     _entry.Name,
		Network:  network,
	}
}

// ConvertModelsDNSEntryToSchemaDNSEntry - converts the custom dns entry,
// resolving its network by name within the tenant in the context
func ConvertModelsDNSEntryToSchemaDNSEntry(ctx context.Context, entry models.DNSEntry) (*schema.DNSEntry, error) {
	network := &schema.Network{Name: entry.Network}
	if err := network.Get(ctx); err != nil {
		return nil, err
	}
	return &schema.DNSEntry{
		TenantID:  scope.ID(ctx),
		NetworkID: network.ID,
		Network:   network,
		Name:      entry.Name,
		Address:   entry.Address,
		Address6:  entry.Address6,
	}, nil
}

func validateNameserverReq(ctx context.Context, ns *schema.Nameserver) error {
	if ns.Name == "" {
		return errors.New("name is required")
	}
	if ns.NetworkID == "" {
		return errors.New("network is required")
	}
	if len(ns.Servers) == 0 {
		return errors.New("atleast one nameserver should be specified")
	}
	err := (&schema.Network{Name: ns.NetworkID}).Get(ctx)
	if err != nil {
		return errors.New("invalid network id")
	}
	for _, nsIPStr := range ns.Servers {
		nsIP := net.ParseIP(nsIPStr)
		if nsIP == nil {
			return errors.New("invalid nameserver " + nsIPStr)
		}
	}
	// check if valid broadcast peers are added
	if len(ns.Nodes) > 0 {
		for nodeID := range ns.Nodes {
			node, err := GetNodeByID(nodeID)
			if err != nil {
				return errors.New("invalid node")
			}
			if node.Network != ns.NetworkID {
				return errors.New("invalid network node")
			}
		}
	}
	if ns.Fallback {
		ns.Domains = []schema.NameserverDomain{}
		ns.MatchAll = false
		return nil
	}
	if !ns.MatchAll && len(ns.Domains) == 0 {
		return errors.New("atleast one match domain is required")
	}
	if !ns.MatchAll {
		for _, domain := range ns.Domains {
			if !IsValidMatchDomain(domain.Domain) {
				return errors.New("invalid match domain")
			}
		}
	}

	return nil
}

func getNameserversForNode(ctx context.Context, node *models.Node) (returnNsLi []models.Nameserver) {
	return nameserversForNode(ctx, node, NodeOwnerUsername(node))
}

func getNameserversForHost(ctx context.Context, h *schema.Host) (returnNsLi []models.Nameserver) {
	if h.DNS != "yes" {
		return
	}
	for _, nodeID := range h.Nodes {
		node, err := GetNodeByID(nodeID)
		if err != nil {
			continue
		}
		owner := NodeOwnerUsername(&node)
		if owner == "" {
			owner = h.OwnerUsername
		}
		returnNsLi = append(returnNsLi, nameserversForNode(ctx, &node, owner)...)
	}
	return
}

// nameserversForNode returns the nameservers in the node's network that target
// the node via an all selector or directly.
func nameserversForNode(ctx context.Context, node *models.Node, owner string) (returnNsLi []models.Nameserver) {
	filters := make(map[string]bool)
	if node.Address.IP != nil {
		filters[node.Address.IP.String()] = true
	}

	if node.Address6.IP != nil {
		filters[node.Address6.IP.String()] = true
	}

	ns := &schema.Nameserver{
		NetworkID: node.Network,
	}
	nsLi, _ := ns.ListByNetwork(ctx)
	for _, nsI := range nsLi {
		if !nsI.Status {
			continue
		}

		filteredIps := FilterOutIPs(nsI.Servers, filters)
		if len(filteredIps) == 0 {
			continue
		}

		_, direct := nsI.Nodes[node.ID.String()]
		if !direct && !NameserverTargetsAll(&nsI, owner) {
			continue
		}

		if nsI.Fallback {
			returnNsLi = append(returnNsLi, models.Nameserver{
				IPs:        filteredIps,
				IsFallback: true,
			})
			continue
		}
		for _, domain := range nsI.Domains {
			returnNsLi = append(returnNsLi, models.Nameserver{
				IPs:            filteredIps,
				MatchDomain:    domain.Domain,
				IsSearchDomain: domain.IsSearchDomain,
				IsADDomain:     domain.IsADDomain,
			})
		}
	}
	return
}

// NameserverTargetsAll reports whether ns targets a node through an all
// selector. All resources ("*" tag) covers nodes only; user devices, which
// have an owner, are covered by All users ("*" user) instead.
func NameserverTargetsAll(ns *schema.Nameserver, owner string) bool {
	if owner == "" {
		_, ok := ns.Tags["*"]
		return ok
	}
	_, ok := ns.Users["*"]
	return ok
}

// RemoveUserFromNameservers drops a deleted user from every nameserver in the
// tenant scoped by ctx.
func RemoveUserFromNameservers(ctx context.Context, username string) error {
	return (&schema.Nameserver{}).RemoveUser(ctx, username)
}

// RemoveUserGroupFromNameservers drops a deleted user group from every
// nameserver in the tenant scoped by ctx.
func RemoveUserGroupFromNameservers(ctx context.Context, groupID schema.UserGroupID) error {
	return (&schema.Nameserver{}).RemoveUserGroup(ctx, groupID.String())
}

// IsValidMatchDomain reports whether s is a valid "match domain".
// Rules (simple/ASCII):
//   - "~." is allowed (match all).
//   - Optional leading "~" allowed (e.g., "~example.com").
//   - Optional single trailing "." allowed (FQDN form).
//   - No wildcards "*", no leading ".", no underscores.
//   - Labels: letters/digits/hyphen (LDH), 1–63 chars, no leading/trailing hyphen.
//   - Total length (without trailing dot) ≤ 253.
func IsValidMatchDomain(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	if s == "~." { // special case: match-all
		return true
	}

	// Strip optional leading "~"
	if strings.HasPrefix(s, "~") {
		s = s[1:]
		if s == "" {
			return false
		}
	}

	// Allow exactly one trailing dot
	if strings.HasSuffix(s, ".") {
		s = s[:len(s)-1]
		if s == "" {
			return false
		}
	}

	// Disallow leading dot, wildcards, underscores
	if strings.HasPrefix(s, ".") || strings.Contains(s, "*") || strings.Contains(s, "_") {
		return false
	}

	// Lowercase for ASCII checks
	s = strings.ToLower(s)

	// Length check
	if len(s) > 253 {
		return false
	}

	// Label regex: LDH, 1–63, no leading/trailing hyphen
	reLabel := regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

	parts := strings.Split(s, ".")
	for _, lbl := range parts {
		if len(lbl) == 0 || len(lbl) > 63 {
			return false
		}
		if !reLabel.MatchString(lbl) {
			return false
		}
	}
	return true
}

// FilterOutIPs removes ips in the filters map from the ips slice.
func FilterOutIPs(ips []string, filters map[string]bool) []string {
	var filteredIps []string
	for _, ip := range ips {
		_, ok := filters[ip]
		if !ok {
			filteredIps = append(filteredIps, ip)
		}
	}

	return filteredIps
}
