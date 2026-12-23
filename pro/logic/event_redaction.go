package logic

import (
	"bytes"
	"encoding/json"
	"slices"

	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
)

// secretFields are the JSON fields that must never reach the audit log, by the
// type of the event's target. Nodes and gateways can embed their host or client.
var secretFields = map[schema.SubjectType][]string{
	schema.DeviceSub:        {"hostpass", "privatekey"},
	schema.NetworkSub:       {"privatekey"},
	schema.NodeSub:          {"hostpass", "privatekey"},
	schema.GatewaySub:       {"hostpass", "privatekey"},
	schema.EnrollmentKeySub: {"value", "token"},
	schema.UserSub:          {"password", "totp_secret"},
	schema.UserInviteSub:    {"invite_code", "invite_url"},
	schema.SettingSub:       {"client_secret", "google_sa_creds_json", "okta_api_token", "email_sender_password"},
}

// redactEvent masks every secret in the event, so that it can be saved and
// exported.
func redactEvent(e models.Event) models.Event {
	fields := secretFields[e.Target.Type]
	e.Source.Info = redactValue(e.Source.Info, fields)
	e.Target.Info = redactValue(e.Target.Info, fields)
	e.Diff.Old = redactValue(e.Diff.Old, fields)
	e.Diff.New = redactValue(e.Diff.New, fields)
	return e
}

// redactValue returns the JSON form of v with the given fields masked. It never
// changes v, which may still be in use.
func redactValue(v any, fields []string) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var parsed any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&parsed); err != nil {
		return nil
	}
	maskFields(parsed, fields)
	return parsed
}

func maskFields(v any, fields []string) {
	switch v := v.(type) {
	case map[string]any:
		for field, value := range v {
			if !slices.Contains(fields, field) {
				maskFields(value, fields)
			} else if value != nil && value != "" {
				v[field] = logic.Mask()
			}
		}
	case []any:
		for _, item := range v {
			maskFields(item, fields)
		}
	}
}
