package store

import (
	"path/filepath"
	"testing"
	"time"

	"netwatch/internal/model"
)

func clientStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "clients.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func clientReport(at time.Time, epoch string, rx, tx int64) model.AgentReport {
	return model.AgentReport{NodeID: "n1", Timestamp: at, ClientTrafficSource: "packet", ClientTrafficEpoch: epoch,
		Clients: []model.ClientSample{{IP: "198.51.100.2", ActiveConns: 1, RxBps: 100, TxBps: 50, SessionRx: rx, SessionTx: tx}}}
}
func ingestClient(t *testing.T, s *Store, r model.AgentReport) {
	t.Helper()
	if err := s.IngestReport(r); err != nil {
		t.Fatal(err)
	}
}
func assertClientTotal(t *testing.T, s *Store, rx, tx int64) {
	t.Helper()
	clients, err := s.GetClients("n1", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(clients) != 1 || clients[0].TotalRx != rx || clients[0].TotalTx != tx {
		t.Fatalf("clients=%+v want rx=%d tx=%d", clients, rx, tx)
	}
}
func TestClientEpochCounterDelta(t *testing.T) {
	s := clientStore(t)
	now := time.Now()
	ingestClient(t, s, clientReport(now, "epoch-a", 100, 200))
	assertClientTotal(t, s, 100, 200)
	ingestClient(t, s, clientReport(now.Add(time.Minute), "epoch-a", 150, 280))
	assertClientTotal(t, s, 150, 280)
	ingestClient(t, s, clientReport(now.Add(time.Minute), "epoch-a", 150, 280))
	assertClientTotal(t, s, 150, 280)
	ingestClient(t, s, clientReport(now.Add(-time.Minute), "epoch-a", 90, 100))
	assertClientTotal(t, s, 150, 280)
	var rx, tx, updated int64
	if err := s.db.QueryRow(`SELECT last_rx,last_tx,updated_at FROM client_ip_counter_state`).Scan(&rx, &tx, &updated); err != nil {
		t.Fatal(err)
	}
	if rx != 150 || tx != 280 || updated != now.Add(time.Minute).Unix() {
		t.Fatalf("state regressed: %d %d %d", rx, tx, updated)
	}
	ingestClient(t, s, clientReport(now.Add(2*time.Minute), "epoch-a", 160, 300))
	assertClientTotal(t, s, 160, 300)
	ingestClient(t, s, clientReport(now.Add(3*time.Minute), "epoch-b", 30, 40))
	assertClientTotal(t, s, 190, 340)
	ingestClient(t, s, clientReport(now.Add(3*time.Minute), "epoch-b", 30, 40))
	assertClientTotal(t, s, 190, 340)
}
func TestClientTrafficUTC8DayBoundary(t *testing.T) {
	s := clientStore(t)
	before := time.Date(2026, 12, 1, 15, 59, 0, 0, time.UTC)
	after := before.Add(2 * time.Minute)
	r1, r2 := clientReport(before, "e", 100, 200), clientReport(after, "e", 140, 260)
	r1.NetRxTotal, r2.NetRxTotal = 1000, 1100
	ingestClient(t, s, r1)
	ingestClient(t, s, r2)
	var nodeDelta int64
	if err := s.db.QueryRow(`SELECT rx_bytes FROM daily_traffic WHERE node_id='n1' AND date='2026-12-02'`).Scan(&nodeDelta); err != nil || nodeDelta != 100 {
		t.Fatalf("node counter UTC+8: %d %v", nodeDelta, err)
	}
	for _, tc := range []struct {
		date   string
		rx, tx int64
	}{{"2026-12-01", 100, 200}, {"2026-12-02", 40, 60}} {
		var rx, tx int64
		if err := s.db.QueryRow(`SELECT rx_bytes,tx_bytes FROM client_ip_daily WHERE date=?`, tc.date).Scan(&rx, &tx); err != nil {
			t.Fatal(err)
		}
		if rx != tc.rx || tx != tc.tx {
			t.Fatalf("%s rx=%d tx=%d", tc.date, rx, tx)
		}
	}
	clients, err := s.GetClientsSince("n1", "2026-12-02", 10)
	if err != nil || len(clients) != 1 || clients[0].TotalRx != 40 || clients[0].TotalTx != 60 {
		t.Fatalf("window: %+v %v", clients, err)
	}
	if since := s.GetClientAccountingSince(); since != "2026-12-01" {
		t.Fatalf("since=%s", since)
	}
}
func TestLegacyAgentCannotPollutePacketTables(t *testing.T) {
	for _, source := range []string{"", "clash", "packet"} {
		t.Run("source="+source, func(t *testing.T) {
			s := clientStore(t)
			r := clientReport(time.Now(), "", 999999, 888888)
			r.ClientTrafficSource = source
			ingestClient(t, s, r)
			assertClientTotal(t, s, 0, 0)
			clients, _ := s.GetClients("n1", 10)
			if clients[0].ActiveConns != 1 || clients[0].RxBps != 0 || clients[0].TxBps != 0 {
				t.Fatalf("live: %+v", clients[0])
			}
			for _, table := range []string{"client_ip_daily", "client_ip_counter_state", "meta"} {
				var n int
				if err := s.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
					t.Fatal(err)
				}
				if n != 0 {
					t.Fatalf("%s contaminated", table)
				}
			}
		})
	}
	s := clientStore(t)
	r := clientReport(time.Now(), "e", 100, 200)
	ingestClient(t, s, r)
	r.ClientTrafficSource = ""
	r.Clients[0].SessionRx = 999999
	ingestClient(t, s, r)
	assertClientTotal(t, s, 100, 200)
	if _, err := s.db.Exec(`INSERT INTO client_ip_traffic(node_id,ip,total_rx,total_tx,last_seen) VALUES('n1','203.0.113.99',999999999,999999999,1)`); err != nil {
		t.Fatal(err)
	}
	assertClientTotal(t, s, 100, 200)
}
func TestClientDailyTrafficAndAccountingSince(t *testing.T) {
	s := clientStore(t)
	if s.GetClientAccountingSince() != "" {
		t.Fatal("unexpected accounting date")
	}
	now := time.Now().In(cstZone)
	yesterday := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, cstZone).AddDate(0, 0, -1)
	ingestClient(t, s, clientReport(yesterday, "e", 100, 200))
	ingestClient(t, s, clientReport(now, "e", 150, 280))
	if got := s.GetClientAccountingSince(); got != yesterday.Format("2006-01-02") {
		t.Fatalf("since=%s", got)
	}
	daily, err := s.GetClientDailyTraffic("n1", "198.51.100.2", 3)
	if err != nil || len(daily) != 3 {
		t.Fatalf("daily=%+v err=%v", daily, err)
	}
	if daily[0].RxBytes != 0 || daily[1].RxBytes != 100 || daily[1].TxBytes != 200 || daily[2].RxBytes != 50 || daily[2].TxBytes != 80 {
		t.Fatalf("daily=%+v", daily)
	}
	if daily[2].Date != now.Format("2006-01-02") {
		t.Fatal("date is not CST")
	}
}
func TestClientQueriesMergeLiveAndFilterRetired(t *testing.T) {
	s := clientStore(t)
	now := time.Now()
	r := clientReport(now, "e", 100, 200)
	ingestClient(t, s, r)
	r.NodeID = "n2"
	r.Clients[0].SessionRx = 999
	ingestClient(t, s, r)
	for _, id := range []string{"n1", "n2"} {
		if err := s.UpsertNode(model.NodeDef{ID: id}, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.RetireNode("n2"); err != nil {
		t.Fatal(err)
	}
	clients, err := s.GetClientsSince("", "", 10)
	if err != nil || len(clients) != 1 || clients[0].NodeID != "n1" {
		t.Fatalf("global %+v %v", clients, err)
	}
	// A later empty report clears only live state, preserving persisted bytes.
	ingestClient(t, s, model.AgentReport{NodeID: "n1", Timestamp: now.Add(time.Minute)})
	clients, err = s.GetClientsSince("n1", "", 10)
	if err != nil || len(clients) != 1 || clients[0].ActiveConns != 0 || clients[0].RxBps != 0 || clients[0].TotalRx != 100 {
		t.Fatalf("offline %+v %v", clients, err)
	}
	// Offline IPs with no traffic in the selected window should not appear as 0B ghosts,
	// and idle heartbeats carrying stale cumulative totals must not refresh last_seen.
	idle := clientReport(now.Add(2*time.Minute), "e", 100, 200)
	idle.Clients[0].ActiveConns = 0
	ingestClient(t, s, idle)
	clients, err = s.GetClientsSince("n1", "9999-01-01", 10)
	if err != nil || len(clients) != 0 {
		t.Fatalf("offline outside window leaked: %+v %v", clients, err)
	}
	clients, err = s.GetClientsSince("n1", "", 10)
	if err != nil || len(clients) != 1 || clients[0].LastSeen.Unix() != now.Unix() {
		t.Fatalf("idle heartbeat refreshed last_seen: %+v want %d", clients, now.Unix())
	}
	// Currently active IPs remain visible even before producing bytes in the new window.
	online := clientReport(now.Add(3*time.Minute), "e", 100, 200)
	online.Clients[0].ActiveConns = 2
	ingestClient(t, s, online)
	clients, err = s.GetClientsSince("n1", "9999-01-01", 10)
	if err != nil || len(clients) != 1 || clients[0].ActiveConns != 2 || clients[0].TotalRx != 0 {
		t.Fatalf("active outside window: %+v %v", clients, err)
	}
}
