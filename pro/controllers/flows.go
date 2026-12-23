package controllers

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
	"github.com/gorilla/mux"
	ch "github.com/gravitl/netmaker/clickhouse"
	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/middleware"
	"github.com/gravitl/netmaker/scope"
	"gorm.io/gorm"
)

func FlowHandlers(r *mux.Router) {
	r.HandleFunc("/api/v1/flows", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(handleListFlows)))).Methods(http.MethodGet)
	r.HandleFunc("/api/v1/flows/sessions", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(handleListFlowSessions)))).Methods(http.MethodGet)
	r.HandleFunc("/api/v1/flows/sessions/{session_id}", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(handleGetFlowSession)))).Methods(http.MethodGet)
	r.HandleFunc("/api/v1/flows/sessions/{session_id}/flows", middleware.Scope(scope.TenantScope, logic.SecurityCheck(true, http.HandlerFunc(handleListFlowSessionFlows)))).Methods(http.MethodGet)
}

const (
	querySelect = `
SELECT
	flow_id, tenant_id, host_id, host_name, network_id,
	protocol, src_port, dst_port,
	icmp_type, icmp_code, direction,
	src_ip, src_type, src_entity_id, src_entity_name,
	dst_ip, dst_type, dst_entity_id, dst_entity_name,
	start_ts, end_ts,
	bytes_sent, bytes_recv,
	packets_sent, packets_recv,
	status, version
FROM flows`
	queryOrder = `
ORDER BY version DESC
LIMIT ? OFFSET ?`
)

// FlowRow represents a single flow log entry
type FlowRow struct {
	FlowID        string    `ch:"flow_id" json:"flow_id"`
	TenantID      string    `ch:"tenant_id" json:"tenant_id"`
	HostID        string    `ch:"host_id" json:"host_id"`
	HostName      string    `ch:"host_name" json:"host_name"`
	NetworkID     string    `ch:"network_id" json:"network_id"`
	Protocol      uint16    `ch:"protocol" json:"protocol"`
	SrcPort       uint16    `ch:"src_port" json:"src_port"`
	DstPort       uint16    `ch:"dst_port" json:"dst_port"`
	ICMPType      uint8     `ch:"icmp_type" json:"icmp_type"`
	ICMPCode      uint8     `ch:"icmp_code" json:"icmp_code"`
	Direction     string    `ch:"direction" json:"direction"`
	SrcIP         string    `ch:"src_ip" json:"src_ip"`
	SrcType       string    `ch:"src_type" json:"src_type"`
	SrcEntityID   string    `ch:"src_entity_id" json:"src_entity_id"`
	SrcEntityName string    `ch:"src_entity_name" json:"src_entity_name"`
	DstIP         string    `ch:"dst_ip" json:"dst_ip"`
	DstType       string    `ch:"dst_type" json:"dst_type"`
	DstEntityID   string    `ch:"dst_entity_id" json:"dst_entity_id"`
	DstEntityName string    `ch:"dst_entity_name" json:"dst_entity_name"`
	StartTs       time.Time `ch:"start_ts" json:"start_ts"`
	EndTs         time.Time `ch:"end_ts" json:"end_ts"`
	BytesSent     uint64    `ch:"bytes_sent" json:"bytes_sent"`
	BytesRecv     uint64    `ch:"bytes_recv" json:"bytes_recv"`
	PacketsSent   uint64    `ch:"packets_sent" json:"packets_sent"`
	PacketsRecv   uint64    `ch:"packets_recv" json:"packets_recv"`
	Status        uint32    `ch:"status" json:"status"`
	Version       time.Time `ch:"version" json:"version"`
}

// @Summary     List flow logs
// @Router      /api/v1/flows [get]
// @Tags        Traffic Logs
// @Security    oauth
// @Produce     json
// @Param       network_id query string false "Filter by network ID"
// @Param       from query string false "Start time in RFC3339 format"
// @Param       to query string false "End time in RFC3339 format"
// @Param       src_type query []string false "Source type filter" collectionFormat(multi)
// @Param       src_entity_id query string false "Source entity ID filter"
// @Param       dst_type query []string false "Destination type filter" collectionFormat(multi)
// @Param       dst_entity_id query string false "Destination entity ID filter"
// @Param       protocol query []string false "Protocol filter" collectionFormat(multi)
// @Param       node_id query string false "Node ID filter"
// @Param       username query string false "Username filter"
// @Param       page query int false "Page number"
// @Param       per_page query int false "Items per page (max 1000)"
// @Success     200 {array} FlowRow
// @Failure     400 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func handleListFlows(w http.ResponseWriter, r *http.Request) {
	if !logic.GetFeatureFlags(r.Context()).EnableFlowLogs || !logic.GetServerSettings(r.Context()).EnableFlowLogs {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("flow logs not enabled"), logic.Forbidden))
		return
	}

	conn, err := ch.FromContext(r.Context())
	if err != nil {
		logic.ReturnErrorResponse(w, r,
			logic.FormatError(fmt.Errorf("clickhouse connection not available: %v", err), logic.Internal))
		return
	}

	q := r.URL.Query()

	// TODO: handle query filters better
	var (
		whereParts []string
		args       []any
	)

	// -1. Tenant filter.
	whereParts = append(whereParts, "tenant_id = ?")
	args = append(args, scope.ID(r.Context()))

	// 0. Network filter.
	networkID := q.Get("network_id")
	if networkID != "" {
		whereParts = append(whereParts, "network_id = ?")
		args = append(args, networkID)
	}

	// 1. Time filtering (start_ts: UInt64 timestamp in ms)
	fromStr := q.Get("from")
	toStr := q.Get("to")

	if fromStr != "" {
		fromVal, err := time.Parse(time.RFC3339, fromStr)
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("invalid 'from' timestamp: %v", err), logic.BadReq))
			return
		}
		whereParts = append(whereParts, "start_ts >= ?")
		args = append(args, fromVal)
	}

	if toStr != "" {
		toVal, err := time.Parse(time.RFC3339, toStr)
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("invalid 'to' timestamp: %v", err), logic.BadReq))
			return
		}
		whereParts = append(whereParts, "start_ts <= ?")
		args = append(args, toVal)
	}

	// 2. Source filters
	if q.Get("src_type") != "" {
		whereParts = append(whereParts, "src_type IN ?")
		args = append(args, q["src_type"])
	}

	srcEntity := q.Get("src_entity_id")
	if srcEntity != "" {
		whereParts = append(whereParts, "src_entity_id = ?")
		args = append(args, srcEntity)
	}

	// 3. Destination filters
	if q.Get("dst_type") != "" {
		whereParts = append(whereParts, "dst_type IN ?")
		args = append(args, q["dst_type"])
	}

	dstEntity := q.Get("dst_entity_id")
	if dstEntity != "" {
		whereParts = append(whereParts, "dst_entity_id = ?")
		args = append(args, dstEntity)
	}

	// 4. Protocol filter
	if q.Get("protocol") != "" {
		whereParts = append(whereParts, "protocol IN ?")
		args = append(args, q["protocol"])
	}

	// 5. Node filter
	nodeID := q.Get("node_id")
	if nodeID != "" {
		node, err := logic.GetNodeByID(nodeID)
		if err != nil {
			errType := logic.Internal
			if errors.Is(err, gorm.ErrRecordNotFound) {
				errType = logic.BadReq
			}
			logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("error fetching node with id %s: %v", nodeID, err), errType))
			return
		}

		if networkID == "" {
			whereParts = append(whereParts, "network_id = ?")
			args = append(args, node.Network)
		} else {
			if networkID != node.Network {
				logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("node with id %s does not belong to network %s", nodeID, networkID), logic.BadReq))
				return
			}
		}

		whereParts = append(whereParts, "host_id = ?")
		args = append(args, node.HostID)
	}

	// 6. User filter
	username := q.Get("username")
	if username != "" {
		if q.Has("src_type") || q.Has("dst_type") ||
			q.Has("src_entity_id") || q.Has("dst_entity_id") {
			logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("cannot provide username filter along with src/dst type and id filters"), logic.BadReq))
			return
		}

		srcTypeStr := "user"
		srcEntity := username
		dstTypeStr := "user"
		dstEntity := username

		whereParts = append(whereParts, "((src_type = ? AND src_entity_id = ?) OR (dst_type = ? AND dst_entity_id = ?))")
		args = append(args, srcTypeStr, srcEntity, dstTypeStr, dstEntity)
	}

	// 7. Ignore flow logs with zero end_ts.
	whereParts = append(whereParts, "end_ts <> ?")
	args = append(args, time.Unix(0, 0))

	// Pagination
	page := parseIntOrDefault(q.Get("page"), 1)
	perPage := parseIntOrDefault(q.Get("per_page"), 100)
	if perPage > 1000 {
		perPage = 1000
	}
	offset := (page - 1) * perPage

	whereSQL := ""
	if len(whereParts) > 0 {
		whereSQL = "WHERE " + strings.Join(whereParts, " AND ")
	}

	query := querySelect + "\n" + whereSQL + "\n" + queryOrder

	args = append(args, perPage, offset)

	rows, err := conn.Query(r.Context(), query, args...)
	if err != nil {
		logic.ReturnErrorResponse(w, r,
			logic.FormatError(fmt.Errorf("error fetching flows: %v", err), logic.Internal))
		return
	}
	defer rows.Close()

	result := make([]FlowRow, 0, 1000)

	for rows.Next() {
		var fr FlowRow
		if err := rows.ScanStruct(&fr); err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("error fetching flows: %v", err), logic.Internal))
			return
		}
		result = append(result, fr)
	}

	logic.ReturnSuccessResponseWithJson(w, r, result, "flows retrieved successfully")
}

func parseIntOrDefault(s string, def int) int {
	if s == "" {
		return def
	}
	v, err := strconv.Atoi(s)
	if err != nil || v <= 0 {
		return def
	}
	return v
}

// Tuple columns are split into parallel arrays so they scan into plain slices.
const sessionSelect = `
SELECT
	session_id, network_id, day,
	src_type, src_id, dst_type, dst_id, dst_name,
	first_event_at, last_event_at, duration_s, status,
	connections, open_connections,
	bytes_sent, bytes_recv,
	src_ips, dst_ips,
	arrayMap(s -> s.1, services)    AS service_protocols,
	arrayMap(s -> s.2, services)    AS service_ports,
	arrayMap(h -> h.1, reported_by) AS reporter_host_ids,
	arrayMap(h -> h.2, reported_by) AS reporter_host_names
FROM sessions`

// FlowSession is the traffic from one source to one destination with no gap of
// 5 minutes or more, split at midnight UTC.
type FlowSession struct {
	SessionID string `json:"session_id"`
	NetworkID string `json:"network_id"`
	// Day (UTC) the session started on.
	Day     time.Time `json:"day"`
	SrcType string    `json:"src_type"`
	SrcID   string    `json:"src_id"`
	DstType string    `json:"dst_type"`
	// DstID is what the destination is grouped on: its entity id (egress route,
	// node, extclient, user, or DNS name for external destinations), else its IP.
	DstID   string `json:"dst_id"`
	DstName string `json:"dst_name"`
	// FirstEventAt is the start of the session's first connection; LastEventAt the latest
	// event of any of its connections (an end, or the start of one still open).
	FirstEventAt    time.Time `json:"first_event_at"`
	LastEventAt     time.Time `json:"last_event_at"`
	DurationSeconds uint64    `json:"duration_s"`
	// Status is "active" while LastEventAt is less than 5 minutes old, else "inactive".
	// Sessions are refreshed every 5 minutes, so it can lag by that much.
	Status          string `json:"status"`
	Connections     uint64 `json:"connections"`
	OpenConnections uint64 `json:"open_connections"`
	// From the source's point of view: sent = upload, recv = download.
	BytesSent  uint64                `json:"bytes_sent"`
	BytesRecv  uint64                `json:"bytes_recv"`
	SrcIPs     []string              `json:"src_ips"`
	DstIPs     []string              `json:"dst_ips"`
	Services   []FlowSessionService  `json:"services"`
	ReportedBy []FlowSessionReporter `json:"reported_by"`
}

type FlowSessionService struct {
	Protocol uint16 `json:"protocol"`
	DstPort  uint16 `json:"dst_port"`
}

type FlowSessionReporter struct {
	HostID   string `json:"host_id"`
	HostName string `json:"host_name"`
}

type flowSessionRow struct {
	SessionID         string    `ch:"session_id"`
	NetworkID         string    `ch:"network_id"`
	Day               time.Time `ch:"day"`
	SrcType           string    `ch:"src_type"`
	SrcID             string    `ch:"src_id"`
	DstType           string    `ch:"dst_type"`
	DstID             string    `ch:"dst_id"`
	DstName           string    `ch:"dst_name"`
	FirstEventAt      time.Time `ch:"first_event_at"`
	LastEventAt       time.Time `ch:"last_event_at"`
	DurationSeconds   uint64    `ch:"duration_s"`
	Status            string    `ch:"status"`
	Connections       uint64    `ch:"connections"`
	OpenConnections   uint64    `ch:"open_connections"`
	BytesSent         uint64    `ch:"bytes_sent"`
	BytesRecv         uint64    `ch:"bytes_recv"`
	SrcIPs            []string  `ch:"src_ips"`
	DstIPs            []string  `ch:"dst_ips"`
	ServiceProtocols  []uint16  `ch:"service_protocols"`
	ServicePorts      []uint16  `ch:"service_ports"`
	ReporterHostIDs   []string  `ch:"reporter_host_ids"`
	ReporterHostNames []string  `ch:"reporter_host_names"`
}

func (row flowSessionRow) toFlowSession() FlowSession {
	services := make([]FlowSessionService, len(row.ServiceProtocols))
	for i := range row.ServiceProtocols {
		services[i] = FlowSessionService{Protocol: row.ServiceProtocols[i], DstPort: row.ServicePorts[i]}
	}
	reporters := make([]FlowSessionReporter, len(row.ReporterHostIDs))
	for i := range row.ReporterHostIDs {
		reporters[i] = FlowSessionReporter{HostID: row.ReporterHostIDs[i], HostName: row.ReporterHostNames[i]}
	}
	return FlowSession{
		SessionID:       row.SessionID,
		NetworkID:       row.NetworkID,
		Day:             row.Day,
		SrcType:         row.SrcType,
		SrcID:           row.SrcID,
		DstType:         row.DstType,
		DstID:           row.DstID,
		DstName:         row.DstName,
		FirstEventAt:    row.FirstEventAt,
		LastEventAt:     row.LastEventAt,
		DurationSeconds: row.DurationSeconds,
		Status:          row.Status,
		Connections:     row.Connections,
		OpenConnections: row.OpenConnections,
		BytesSent:       row.BytesSent,
		BytesRecv:       row.BytesRecv,
		SrcIPs:          row.SrcIPs,
		DstIPs:          row.DstIPs,
		Services:        services,
		ReportedBy:      reporters,
	}
}

// flowLogsConn checks flow logs are enabled and returns the clickhouse connection,
// writing the error response and returning nil otherwise.
func flowLogsConn(w http.ResponseWriter, r *http.Request) clickhouse.Conn {
	if !logic.GetFeatureFlags(r.Context()).EnableFlowLogs || !logic.GetServerSettings(r.Context()).EnableFlowLogs {
		logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("flow logs not enabled"), logic.Forbidden))
		return nil
	}

	conn, err := ch.FromContext(r.Context())
	if err != nil {
		logic.ReturnErrorResponse(w, r,
			logic.FormatError(fmt.Errorf("clickhouse connection not available: %v", err), logic.Internal))
		return nil
	}
	return conn
}

// @Summary     List traffic sessions
// @Description Sessions group the connections from one source to one destination, split
// @Description wherever there is no traffic for 5 minutes or more, and at midnight UTC.
// @Description Sessions from today and yesterday (UTC) are recomputed every 5 minutes, so
// @Description they may still grow, merge or (rarely) change session_id.
// @Router      /api/v1/flows/sessions [get]
// @Tags        Traffic Logs
// @Security    oauth
// @Produce     json
// @Param       network_id query string false "Filter by network ID"
// @Param       from query string false "Only sessions active at or after this time (RFC3339)"
// @Param       to query string false "Only sessions active at or before this time (RFC3339)"
// @Param       src_type query []string false "Source type filter (user, node, extclient)" collectionFormat(multi)
// @Param       src_id query string false "Source entity ID filter"
// @Param       username query string false "Sessions of this user (same as src_type=user&src_id=<username>)"
// @Param       dst_type query []string false "Destination type filter" collectionFormat(multi)
// @Param       dst_id query string false "Destination filter: entity ID (egress route, node, extclient, user or DNS name) or IP, as returned in dst_id"
// @Param       status query string false "Session status filter (active, inactive)"
// @Param       page query int false "Page number"
// @Param       per_page query int false "Items per page (max 1000)"
// @Success     200 {array} FlowSession
// @Failure     400 {object} models.ErrorResponse
// @Failure     403 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func handleListFlowSessions(w http.ResponseWriter, r *http.Request) {
	conn := flowLogsConn(w, r)
	if conn == nil {
		return
	}

	q := r.URL.Query()

	whereParts := []string{"tenant_id = ?"}
	args := []any{scope.ID(r.Context())}

	if networkID := q.Get("network_id"); networkID != "" {
		whereParts = append(whereParts, "network_id = ?")
		args = append(args, networkID)
	}

	// Sessions overlapping [from, to].
	if fromStr := q.Get("from"); fromStr != "" {
		from, err := time.Parse(time.RFC3339, fromStr)
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("invalid 'from' timestamp: %v", err), logic.BadReq))
			return
		}
		whereParts = append(whereParts, "last_event_at >= ?")
		args = append(args, from)
	}
	if toStr := q.Get("to"); toStr != "" {
		to, err := time.Parse(time.RFC3339, toStr)
		if err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("invalid 'to' timestamp: %v", err), logic.BadReq))
			return
		}
		// day is part of the sort key, so this also skips whole days.
		whereParts = append(whereParts, "day <= toDate(?, 'UTC')", "first_event_at <= ?")
		args = append(args, to, to)
	}

	if username := q.Get("username"); username != "" {
		if q.Has("src_type") || q.Has("src_id") {
			logic.ReturnErrorResponse(w, r, logic.FormatError(errors.New("cannot provide username filter along with src_type or src_id"), logic.BadReq))
			return
		}
		whereParts = append(whereParts, "src_type = 'user'", "src_id = ?")
		args = append(args, username)
	}
	if q.Get("src_type") != "" {
		whereParts = append(whereParts, "src_type IN ?")
		args = append(args, q["src_type"])
	}
	if srcID := q.Get("src_id"); srcID != "" {
		whereParts = append(whereParts, "src_id = ?")
		args = append(args, srcID)
	}
	if q.Get("dst_type") != "" {
		whereParts = append(whereParts, "dst_type IN ?")
		args = append(args, q["dst_type"])
	}
	if dstID := q.Get("dst_id"); dstID != "" {
		whereParts = append(whereParts, "dst_id = ?")
		args = append(args, dstID)
	}
	if status := q.Get("status"); status != "" {
		if status != "active" && status != "inactive" {
			logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("invalid status %q: must be active or inactive", status), logic.BadReq))
			return
		}
		whereParts = append(whereParts, "status = ?")
		args = append(args, status)
	}

	page := parseIntOrDefault(q.Get("page"), 1)
	perPage := parseIntOrDefault(q.Get("per_page"), 100)
	if perPage > 1000 {
		perPage = 1000
	}
	args = append(args, perPage, (page-1)*perPage)

	query := sessionSelect + "\nWHERE " + strings.Join(whereParts, " AND ") + `
ORDER BY first_event_at DESC, session_id
LIMIT ? OFFSET ?`

	rows, err := conn.Query(r.Context(), query, args...)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("error fetching sessions: %v", err), logic.Internal))
		return
	}
	defer rows.Close()

	result := make([]FlowSession, 0, perPage)
	for rows.Next() {
		var row flowSessionRow
		if err := rows.ScanStruct(&row); err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("error fetching sessions: %v", err), logic.Internal))
			return
		}
		result = append(result, row.toFlowSession())
	}
	if err := rows.Err(); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("error fetching sessions: %v", err), logic.Internal))
		return
	}

	logic.ReturnSuccessResponseWithJson(w, r, result, "sessions retrieved successfully")
}

// getFlowSession loads the session named by the session_id route variable, writing the
// error response and returning nil if it can't.
func getFlowSession(w http.ResponseWriter, r *http.Request, conn clickhouse.Conn) *FlowSession {
	sessionID, err := uuid.Parse(mux.Vars(r)["session_id"])
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("invalid session id: %v", err), logic.BadReq))
		return nil
	}

	rows, err := conn.Query(r.Context(),
		sessionSelect+"\nWHERE tenant_id = ? AND session_id = toUUID(?)\nLIMIT 1",
		scope.ID(r.Context()), sessionID.String())
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("error fetching session: %v", err), logic.Internal))
		return nil
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("error fetching session: %v", err), logic.Internal))
			return nil
		}
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("session %s not found", sessionID), logic.NotFound))
		return nil
	}

	var row flowSessionRow
	if err := rows.ScanStruct(&row); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("error fetching session: %v", err), logic.Internal))
		return nil
	}
	session := row.toFlowSession()
	return &session
}

// @Summary     Get a traffic session
// @Description A session_id disappears if the session is merged into an earlier one, which
// @Description can happen while it is from today or yesterday (UTC); that returns 404.
// @Router      /api/v1/flows/sessions/{session_id} [get]
// @Tags        Traffic Logs
// @Security    oauth
// @Produce     json
// @Param       session_id path string true "Session ID"
// @Success     200 {object} FlowSession
// @Failure     400 {object} models.ErrorResponse
// @Failure     403 {object} models.ErrorResponse
// @Failure     404 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func handleGetFlowSession(w http.ResponseWriter, r *http.Request) {
	conn := flowLogsConn(w, r)
	if conn == nil {
		return
	}

	session := getFlowSession(w, r, conn)
	if session == nil {
		return
	}

	logic.ReturnSuccessResponseWithJson(w, r, session, "session retrieved successfully")
}

// @Summary     List the flow logs of a traffic session
// @Description Every flow log, from every reporting host, of the connections that make up
// @Description the session, oldest first. Like /api/v1/flows, only logs of finished
// @Description connections (non-zero end_ts) are returned.
// @Router      /api/v1/flows/sessions/{session_id}/flows [get]
// @Tags        Traffic Logs
// @Security    oauth
// @Produce     json
// @Param       session_id path string true "Session ID"
// @Param       page query int false "Page number"
// @Param       per_page query int false "Items per page (max 1000)"
// @Success     200 {array} FlowRow
// @Failure     400 {object} models.ErrorResponse
// @Failure     403 {object} models.ErrorResponse
// @Failure     404 {object} models.ErrorResponse
// @Failure     500 {object} models.ErrorResponse
func handleListFlowSessionFlows(w http.ResponseWriter, r *http.Request) {
	conn := flowLogsConn(w, r)
	if conn == nil {
		return
	}

	session := getFlowSession(w, r, conn)
	if session == nil {
		return
	}

	q := r.URL.Query()
	page := parseIntOrDefault(q.Get("page"), 1)
	perPage := parseIntOrDefault(q.Get("per_page"), 100)
	if perPage > 1000 {
		perPage = 1000
	}

	// A session's connections are those of its (source, destination, day) that started
	// within [first_event_at, last_event_at]: the next session can only start 5+ minutes
	// after last_event_at. Their flows are matched on the connection 5-tuple, and every flow row of
	// a connection carries the connection's start in start_ts.
	tenantID := scope.ID(r.Context())
	// As epoch ms, so the bounds keep their millisecond precision when bound.
	firstEventAt, lastEventAt := session.FirstEventAt.UnixMilli(), session.LastEventAt.UnixMilli()
	day := session.Day.UTC().Format(time.DateOnly)
	query := querySelect + `
WHERE tenant_id = ? AND network_id = ?
  AND src_type = ? AND src_entity_id = ?
  AND start_ts >= fromUnixTimestamp64Milli(?) AND start_ts <= fromUnixTimestamp64Milli(?)
  AND end_ts <> ?
  AND (src_ip, dst_ip, src_port, dst_port, protocol) IN (
	SELECT src_ip, dst_ip, src_port, dst_port, protocol
	FROM connections_final
	WHERE tenant_id = ? AND network_id = ?
	  AND start_hour >= toStartOfHour(fromUnixTimestamp64Milli(?)) AND start_hour <= fromUnixTimestamp64Milli(?)
	  AND src_type = ? AND src_id = ?
	  AND dst_type = ? AND dst_id = ?
	  AND started_at >= fromUnixTimestamp64Milli(?) AND started_at <= fromUnixTimestamp64Milli(?)
	  AND toDate(started_at, 'UTC') = toDate(?)
  )
ORDER BY start_ts ASC, version ASC
LIMIT ? OFFSET ?`

	args := []any{
		tenantID, session.NetworkID,
		session.SrcType, session.SrcID,
		firstEventAt, lastEventAt,
		time.Unix(0, 0),

		tenantID, session.NetworkID,
		firstEventAt, lastEventAt,
		session.SrcType, session.SrcID,
		session.DstType, session.DstID,
		firstEventAt, lastEventAt,
		day,

		perPage, (page - 1) * perPage,
	}

	rows, err := conn.Query(r.Context(), query, args...)
	if err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("error fetching session flows: %v", err), logic.Internal))
		return
	}
	defer rows.Close()

	result := make([]FlowRow, 0, perPage)
	for rows.Next() {
		var fr FlowRow
		if err := rows.ScanStruct(&fr); err != nil {
			logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("error fetching session flows: %v", err), logic.Internal))
			return
		}
		result = append(result, fr)
	}
	if err := rows.Err(); err != nil {
		logic.ReturnErrorResponse(w, r, logic.FormatError(fmt.Errorf("error fetching session flows: %v", err), logic.Internal))
		return
	}

	logic.ReturnSuccessResponseWithJson(w, r, result, "session flows retrieved successfully")
}
