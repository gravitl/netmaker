package controller

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/gravitl/netmaker/db"
	"github.com/gravitl/netmaker/logic"
	"github.com/gravitl/netmaker/models"
	"github.com/gravitl/netmaker/schema"
	"github.com/gravitl/netmaker/scope"
)

// hostToggles holds the settings that reInit can copy from the tenant to hosts.
type hostToggles struct {
	autoUpdate, flowLogs, ssh, pqc bool
}

func (h hostToggles) settings() models.ServerSettings {
	s := logic.GetDefaultTenantSettings()
	s.NetclientAutoUpdate = h.autoUpdate
	s.EnableFlowLogs = h.flowLogs
	s.ManageSSH = h.ssh
	s.EnablePQC = h.pqc
	return s
}

func TestReInitAppliesTogglesToHosts(t *testing.T) {
	ctx := scope.WithContext(db.WithContext(context.Background()), scope.TenantScope, defaultTenantID)
	all := hostToggles{autoUpdate: true, flowLogs: true, ssh: true, pqc: true}
	none := hostToggles{}

	for _, tc := range []struct {
		name       string
		curr, new  hostToggles
		host, want hostToggles
		version    string
		force      bool
	}{
		{name: "enable PQC, others off", curr: none, new: hostToggles{pqc: true}, host: none, want: none},
		{name: "enable PQC, others on", curr: hostToggles{autoUpdate: true, flowLogs: true, ssh: true}, new: all, host: none, want: none},
		{name: "enable PQC with force", curr: none, new: hostToggles{pqc: true}, host: none, want: hostToggles{pqc: true}, force: true},
		{name: "enable PQC with force on an old host", curr: none, new: hostToggles{pqc: true}, host: none, want: none, version: "v1.8.0", force: true},
		{name: "enable SSH, PQC off", curr: hostToggles{autoUpdate: true, flowLogs: true}, new: hostToggles{autoUpdate: true, flowLogs: true, ssh: true}, host: none, want: none},
		{name: "enable flow logs, others off", curr: none, new: hostToggles{flowLogs: true}, host: none, want: none},
		{name: "enable auto update, others off", curr: none, new: hostToggles{autoUpdate: true}, host: none, want: none},
		{name: "enable all with force", curr: none, new: all, host: none, want: all, force: true},
		{name: "disable all", curr: all, new: none, host: all, want: none},
		{name: "disable SSH while enabling PQC", curr: hostToggles{ssh: true}, new: hostToggles{pqc: true}, host: hostToggles{ssh: true}, want: none},
		{name: "force without a change", curr: all, new: all, host: none, want: none, force: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.version == "" {
				tc.version = logic.MinPQCVersion
			}
			host := schema.Host{
				ID:             uuid.New(),
				TenantID:       defaultTenantID,
				Name:           "reinit-toggles",
				Version:        tc.version,
				AutoUpdate:     tc.host.autoUpdate,
				EnableFlowLogs: tc.host.flowLogs,
				ManageSSH:      tc.host.ssh,
				EnablePQC:      tc.host.pqc,
			}
			if err := host.Upsert(ctx); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = (&schema.Host{ID: host.ID}).Delete(ctx) })

			reInit(ctx, tc.curr.settings(), tc.new.settings(), tc.force)

			saved := schema.Host{ID: host.ID}
			if err := saved.Get(ctx); err != nil {
				t.Fatal(err)
			}
			got := hostToggles{saved.AutoUpdate, saved.EnableFlowLogs, saved.ManageSSH, saved.EnablePQC}
			if got != tc.want {
				t.Errorf("host toggles = %+v, want %+v", got, tc.want)
			}
		})
	}
}
