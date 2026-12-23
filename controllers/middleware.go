package controller

import (
	"net/http"
	"strings"

	"github.com/gorilla/mux"
	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/schema"
)

func routeDeclaresQuery(currentRoute *mux.Route, keys ...string) bool {
	templates, err := currentRoute.GetQueriesTemplates()
	if err != nil {
		return false
	}
	for _, t := range templates {
		declaredKey := strings.SplitN(t, "=", 2)[0]
		for _, key := range keys {
			if declaredKey == key {
				return true
			}
		}
	}
	return false
}

// declaredNetworkQuery returns the query key the route uses for its network, or
// an empty string if it declares none.
func declaredNetworkQuery(currentRoute *mux.Route) string {
	for _, key := range []string{"network", "network_id"} {
		if routeDeclaresQuery(currentRoute, key) {
			return key
		}
	}
	return ""
}

func routeDeclaresUsernameQuery(currentRoute *mux.Route) bool {
	return routeDeclaresQuery(currentRoute, "username")
}

func userMiddleWare(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var params = mux.Vars(r)
		currentRoute := mux.CurrentRoute(r)
		route, err := currentRoute.GetPathTemplate()
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(err, "badrequest"))
			return
		}
		if r.Method == http.MethodPost && route == "/api/extclients/{network}/{nodeid}" {
			node, err := logic.GetNodeByID(params["nodeid"])
			if err == nil {
				params["network"] = node.Network
			}
		}
		r.Header.Set("IS_NETWORK_ACCESS", "yes")
		r.Header.Set("TARGET_RSRC", "")
		r.Header.Set("RSRC_TYPE", "")
		r.Header.Set("TARGET_RSRC_ID", "")
		r.Header.Set("RAC", "")
		r.Header.Set("NET_ID", params["network"])
		if params["network"] == "" {
			// Only trust the key the route declares, since that is the one the
			// handler acts on. Any other key is ignored.
			if key := declaredNetworkQuery(currentRoute); key != "" {
				r.Header.Set("NET_ID", r.URL.Query().Get(key))
			}
		}
		if strings.Contains(route, "host") || strings.Contains(route, "nodes") || strings.Contains(route, "pending_hosts") {
			r.Header.Set("TARGET_RSRC", schema.HostRsrc.String())
		}
		if strings.Contains(route, "dns") {
			r.Header.Set("TARGET_RSRC", schema.DnsRsrc.String())
		}
		if strings.Contains(route, "rac") {
			r.Header.Set("RAC", "true")
		}
		if strings.Contains(route, "users") {
			r.Header.Set("TARGET_RSRC", schema.UserRsrc.String())
		}
		if strings.Contains(route, "ingress") {
			r.Header.Set("TARGET_RSRC", schema.RemoteAccessGwRsrc.String())
		}
		if strings.Contains(route, "createrelay") || strings.Contains(route, "deleterelay") {
			r.Header.Set("TARGET_RSRC", schema.RelayRsrc.String())
		}
		if strings.Contains(route, "gateway") {
			r.Header.Set("TARGET_RSRC", schema.GatewayRsrc.String())
		}

		if strings.Contains(route, "egress") {
			r.Header.Set("TARGET_RSRC", schema.EgressGwRsrc.String())
		}
		if strings.Contains(route, "networks") {
			r.Header.Set("TARGET_RSRC", schema.NetworkRsrc.String())
		}
		// Map/topology reads after 'networks': network users have HostRsrc
		// read but not NetworkRsrc. Same override as /graph.
		if strings.Contains(route, "graph") ||
			strings.Contains(route, "/topology") ||
			strings.Contains(route, "/connections") {
			r.Header.Set("TARGET_RSRC", schema.HostRsrc.String())
		}
		if strings.Contains(route, "acls") {
			r.Header.Set("TARGET_RSRC", schema.AclRsrc.String())
		}
		if strings.Contains(route, "tags") {
			r.Header.Set("TARGET_RSRC", schema.TagRsrc.String())
		}
		if strings.Contains(route, "extclients") || strings.Contains(route, "client_conf") {
			r.Header.Set("TARGET_RSRC", schema.ExtClientsRsrc.String())
		}
		if strings.Contains(route, "enrollment-keys") {
			r.Header.Set("TARGET_RSRC", schema.EnrollmentKeysRsrc.String())
		}
		if strings.Contains(route, "posture_check") {
			r.Header.Set("TARGET_RSRC", schema.PostureCheckRsrc.String())
		}
		if strings.Contains(route, "activity") {
			r.Header.Set("TARGET_RSRC", schema.ActivityRsrc.String())
		}
		if strings.Contains(route, "/user/activity") {
			r.Header.Set("TARGET_RSRC", schema.UserActivityRsrc.String())
		}
		if strings.Contains(route, "/network/activity") {
			r.Header.Set("TARGET_RSRC", schema.NetworkActivityRsrc.String())
		}
		if strings.Contains(route, "nameserver") {
			r.Header.Set("TARGET_RSRC", schema.NameserverRsrc.String())
		}
		if strings.Contains(route, "jit") {
			r.Header.Set("TARGET_RSRC", schema.JitAdminRsrc.String())
		}
		if strings.Contains(route, "jit_user") {
			r.Header.Set("TARGET_RSRC", schema.JitUserRsrc.String())
		}
		if strings.Contains(route, "device") {
			r.Header.Set("TARGET_RSRC", schema.NetworkRsrc.String())
		}
		if strings.Contains(route, "metrics") {
			// Network-scoped metrics are node/host reads; network users have
			// HostRsrc read but not MetricRsrc. Tenant-wide /api/metrics keeps
			// MetricRsrc (TenantPermissionsCheck allows it).
			if r.Header.Get("NET_ID") != "" {
				r.Header.Set("TARGET_RSRC", schema.HostRsrc.String())
			} else {
				r.Header.Set("TARGET_RSRC", schema.MetricRsrc.String())
			}
		}
		if strings.Contains(route, "flows") {
			r.Header.Set("TARGET_RSRC", schema.TrafficFlow.String())
			if netID := r.URL.Query().Get("network_id"); netID != "" {
				r.Header.Set("NET_ID", netID)
			}
		}
		if keyID, ok := params["keyID"]; ok {
			r.Header.Set("TARGET_RSRC_ID", keyID)
		}
		if nodeID, ok := params["nodeid"]; ok && r.Header.Get("TARGET_RSRC") != schema.ExtClientsRsrc.String() {
			r.Header.Set("TARGET_RSRC_ID", nodeID)
		}
		if strings.Contains(route, "failover") {
			r.Header.Set("TARGET_RSRC", schema.FailOverRsrc.String())
			nodeID := r.Header.Get("TARGET_RSRC_ID")
			node, _ := logic.GetNodeByID(nodeID)
			r.Header.Set("NET_ID", node.Network)

		}
		if strings.Contains(route, "auto_relayed_peers") {
			r.Header.Set("TARGET_RSRC", schema.HostRsrc.String())
			nodeID := r.Header.Get("TARGET_RSRC_ID")
			node, _ := logic.GetNodeByID(nodeID)
			r.Header.Set("NET_ID", node.Network)
		}
		if hostID, ok := params["hostid"]; ok {
			r.Header.Set("TARGET_RSRC_ID", hostID)
		}
		if clientID, ok := params["clientid"]; ok {
			r.Header.Set("TARGET_RSRC_ID", clientID)
		}
		if netID, ok := params["networkname"]; ok {
			if !strings.Contains(route, "acls") {
				r.Header.Set("TARGET_RSRC_ID", netID)
			}
			r.Header.Set("NET_ID", params["networkname"])
		}

		if userID, ok := params["username"]; ok {
			r.Header.Set("TARGET_RSRC_ID", userID)
		} else if routeDeclaresUsernameQuery(currentRoute) {
			if username := r.URL.Query().Get("username"); username != "" {
				r.Header.Set("TARGET_RSRC_ID", username)
			}
		}
		if r.Header.Get("NET_ID") == "" && (r.Header.Get("TARGET_RSRC_ID") == "" ||
			r.Header.Get("TARGET_RSRC") == schema.EnrollmentKeysRsrc.String() ||
			r.Header.Get("TARGET_RSRC") == schema.UserRsrc.String() ||
			r.Header.Get("TARGET_RSRC") == schema.UserActivityRsrc.String() ||
			r.Header.Get("TARGET_RSRC") == schema.ActivityRsrc.String() ||
			r.Header.Get("TARGET_RSRC") == schema.HostRsrc.String()) {
			r.Header.Set("IS_NETWORK_ACCESS", "no")
		}
		r.Header.Set("RSRC_TYPE", r.Header.Get("TARGET_RSRC"))
		handler.ServeHTTP(w, r)
	})
}
