package service

import (
	"path/filepath"
	"testing"
	"time"

	"netwatch/internal/config"
	"netwatch/internal/model"
	"netwatch/internal/store"
)

func TestClientTrafficViewsUseNodeAccountingWindows(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "views.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := &config.Config{Nodes: []model.NodeDef{{ID: "n1", Name: "node1", ResetDay: 1}, {ID: "n2", Name: "node2", ResetDay: 15}}}
	a := NewAggregator(cfg, st)
	if err := a.SyncConfigNodes(); err != nil {
		t.Fatal(err)
	}
	now := time.Now().In(cstZone)
	for _, nd := range cfg.Nodes {
		start, err := time.ParseInLocation("2006-01-02", billingCycleStart(now, nd.ResetDay), cstZone)
		if err != nil {
			t.Fatal(err)
		}
		for i, at := range []time.Time{start.Add(-time.Minute), now} {
			r := model.AgentReport{NodeID: nd.ID, Timestamp: at, ClientTrafficSource: "packet", ClientTrafficEpoch: "e", Clients: []model.ClientSample{{IP: "198.51.100.2", ActiveConns: 1, SessionRx: 100 + int64(i)*50, SessionTx: 200 + int64(i)*80}}}
			if err := st.IngestReport(r); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := st.SaveGeo("198.51.100.2", "测试地区"); err != nil {
		t.Fatal(err)
	}
	since := st.GetClientAccountingSince()
	overview, err := a.BuildOverview("today")
	if err != nil {
		t.Fatal(err)
	}
	if overview.ClientAccountingSince != since || len(overview.TopClients) != 2 {
		t.Fatalf("overview=%+v", overview)
	}
	for _, c := range overview.TopClients {
		if c.TotalRx != 50 || c.TotalTx != 80 {
			t.Fatalf("today leaked older bytes: %+v", c)
		}
	}
	for _, nd := range cfg.Nodes {
		detail, err := a.BuildNodeDetail(nd.ID, "1h")
		if err != nil {
			t.Fatal(err)
		}
		if detail.ClientAccountingSince != since || len(detail.ClientIPs) != 1 || detail.ClientIPs[0].TotalRx != 50 || detail.ClientIPs[0].TotalTx != 80 {
			t.Fatalf("detail=%+v", detail)
		}
	}
	clients, err := a.AllClientsEnriched(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(clients) != 2 {
		t.Fatalf("clients=%+v", clients)
	}
	for _, c := range clients {
		if c.TotalRx != 50 || c.TotalTx != 80 || c.AccountingSince != since || c.NodeName == "" {
			t.Fatalf("cycle=%+v", c)
		}
	}
}
