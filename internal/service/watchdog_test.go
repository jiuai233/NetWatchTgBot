package service

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"netwatch/internal/config"
	"netwatch/internal/model"
	"netwatch/internal/store"
)

func newTestWatchdog(t *testing.T) (*Watchdog, *store.Store, *[]string) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	agg := NewAggregator(&config.Config{}, st)
	var msgs []string
	w := NewWatchdog(agg, st, func(text string) {
		msgs = append(msgs, text)
	})
	return w, st, &msgs
}

func TestWatchdogQuotaTieredAlertsNoSpam(t *testing.T) {
	w, st, msgs := newTestWatchdog(t)
	nd := model.NodeDef{ID: "n1", Name: "日本节点", QuotaGB: 100, ResetDay: 1}
	if err := st.UpsertNode(nd, false); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 11, 20, 12, 0, 0, 0, w.cst)
	cycStart := billingCycleStart(now, 1)

	// 82% -> triggers quota_80 once
	if err := st.SetCycleCalibration("n1", cycStart, 82*1024*1024*1024); err != nil {
		t.Fatal(err)
	}
	w.checkNodeQuota(nd, now)
	w.checkNodeQuota(nd, now.Add(time.Minute))
	if len(*msgs) != 1 || !strings.Contains((*msgs)[0], "80%") {
		t.Fatalf("expected single 80%% alert, got: %v", *msgs)
	}

	// Jump to 105% -> triggers quota_100 once (skips duplicate 90% alert)
	if err := st.SetCycleCalibration("n1", cycStart, 105*1024*1024*1024); err != nil {
		t.Fatal(err)
	}
	w.checkNodeQuota(nd, now.Add(2*time.Minute))
	w.checkNodeQuota(nd, now.Add(3*time.Minute))
	if len(*msgs) != 2 || !strings.Contains((*msgs)[1], "100%") {
		t.Fatalf("expected 100%% alert next, got: %v", *msgs)
	}

	// Next billing cycle resets alert deduplication
	nextCycleNow := time.Date(2026, 12, 5, 12, 0, 0, 0, w.cst)
	nextCycStart := billingCycleStart(nextCycleNow, 1)
	if err := st.SetCycleCalibration("n1", nextCycStart, 92*1024*1024*1024); err != nil {
		t.Fatal(err)
	}
	w.checkNodeQuota(nd, nextCycleNow)
	if len(*msgs) != 3 || !strings.Contains((*msgs)[2], "90%") {
		t.Fatalf("expected 90%% alert in new cycle, got: %v", *msgs)
	}
}

func TestWatchdogExpiryReminderAndAutoRenew(t *testing.T) {
	w, st, msgs := newTestWatchdog(t)
	nd := model.NodeDef{
		ID:           "n-renew",
		Name:         "续费机",
		ExpireDate:   "2026-11-23",
		AutoRenew:    true,
		BillingCycle: "monthly",
	}
	if err := st.UpsertNode(nd, false); err != nil {
		t.Fatal(err)
	}

	// 3 days left -> reminder once
	t3 := time.Date(2026, 11, 20, 10, 0, 0, 0, w.cst)
	w.checkNodeExpiry(nd, t3)
	w.checkNodeExpiry(nd, t3.Add(time.Hour))
	if len(*msgs) != 1 || !strings.Contains((*msgs)[0], "3") {
		t.Fatalf("expected 3-day reminder, got: %v", *msgs)
	}

	// Past expiry -> auto renew to 2026-12-23
	tExpired := time.Date(2026, 11, 24, 1, 0, 0, 0, w.cst)
	w.checkNodeExpiry(nd, tExpired)
	if len(*msgs) != 2 || !strings.Contains((*msgs)[1], "2026-12-23") {
		t.Fatalf("expected auto-renew to 2026-12-23, got: %v", *msgs)
	}

	// Verify DB persisted new date and UpsertNode(overwrite=true) with stale config keeps 2026-12-23
	if err := st.UpsertNode(nd, true); err != nil {
		t.Fatal(err)
	}
	nodes, err := st.ListNodes()
	if err != nil || len(nodes) != 1 || nodes[0].ExpireDate != "2026-12-23" {
		t.Fatalf("expected preserved expire_date 2026-12-23, got: %+v err=%v", nodes, err)
	}
}

func TestBuildOverviewAndWatchdogDetectBlockedProxy(t *testing.T) {
	w, st, _ := newTestWatchdog(t)
	nd := model.NodeDef{ID: "vps-144", Name: "144", Host: "", Port: 20004, Protocol: "VLESS"}
	if err := st.UpsertNode(nd, false); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := st.IngestReport(model.AgentReport{NodeID: "vps-144", Timestamp: now, CPUPct: 5}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveProbes("vps-144", []model.ProbeEntry{
		{Name: "广东广州 · 电信", Tag: "gd", LatencyMs: 0, LossPct: 100, Status: "down", UpdatedAt: now},
		{Name: "广东深圳 · 移动", Tag: "gd", LatencyMs: 0, LossPct: 0, Status: "down", UpdatedAt: now},
	}); err != nil {
		t.Fatal(err)
	}

	ov, err := w.agg.BuildOverview("month")
	if err != nil || len(ov.Nodes) != 1 {
		t.Fatalf("BuildOverview err=%v nodes=%v", err, ov.Nodes)
	}
	n := ov.Nodes[0]
	if !n.Online || n.ProxyState != "down" || n.HealthLabel != "不可用" {
		t.Fatalf("expected Online=true ProxyState=down 不可用, got: %+v", n)
	}

	reason := w.inspectNode(nd, now)
	if !strings.Contains(reason, "广东探测全超时/阻断") {
		t.Fatalf("expected watchdog issue for blocked GD probes, got: %q", reason)
	}
}

func TestCycleExtraQuotaResetAlertsAndNextCycleExpiry(t *testing.T) {
	w, st, msgs := newTestWatchdog(t)
	nd := model.NodeDef{ID: "vps-154", Name: "154 美国洛杉矶", QuotaGB: 700, ResetDay: 4}
	if err := st.UpsertNode(nd, false); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 11, 23, 10, 0, 0, 0, w.cst)
	cycStart := billingCycleStart(now, 4)

	// 1. 700.06 GB / 700 GB -> triggers 100% alert
	if err := st.SetCycleCalibration("vps-154", cycStart, 700*bytesPerGB+64*1024*1024); err != nil {
		t.Fatal(err)
	}
	w.checkNodeQuota(nd, now)
	if len(*msgs) != 1 || !strings.Contains((*msgs)[0], "100%") {
		t.Fatalf("expected 100%% alert, got: %v", *msgs)
	}

	// 2. Add +200 GB for current cycle -> effective 900 GB (~77.8%), clears 80/90/100 alerts
	upd, err := w.agg.addNodeCycleQuotaGBAt("vps-154", 200, now)
	if err != nil {
		t.Fatalf("add extra quota: %v", err)
	}
	if upd.EffectiveBytes != 900*bytesPerGB || upd.ExtraQuotaBytes != 200*bytesPerGB {
		t.Fatalf("unexpected quota update: %+v", upd)
	}
	w.checkNodeQuota(nd, now.Add(time.Minute))
	if len(*msgs) != 1 {
		t.Fatalf("expected no alert at 77.8%%, got: %v", *msgs)
	}

	// 3. Usage climbs to 730 GB (81.1% of 900 GB) -> re-triggers 80% alert with extra note
	if err := st.SetCycleCalibration("vps-154", cycStart, 730*bytesPerGB); err != nil {
		t.Fatal(err)
	}
	w.checkNodeQuota(nd, now.Add(2*time.Minute))
	if len(*msgs) != 2 || !strings.Contains((*msgs)[1], "80%") || !strings.Contains((*msgs)[1], "含本期 +200 GB") || !strings.Contains((*msgs)[1], "/ 900 GB") {
		t.Fatalf("expected re-triggered 80%% alert with extra quota, got: %v", *msgs)
	}

	// 4. Subtract -50 GB then clamp to 0
	upd2, err := w.agg.addNodeCycleQuotaGBAt("vps-154", -50, now)
	if err != nil || upd2.ExtraQuotaBytes != 150*bytesPerGB || upd2.EffectiveBytes != 850*bytesPerGB {
		t.Fatalf("unexpected subtract update: %+v err=%v", upd2, err)
	}
	upd3, err := w.agg.addNodeCycleQuotaGBAt("vps-154", -500, now)
	if err != nil || upd3.ExtraQuotaBytes != 0 || upd3.EffectiveBytes != 700*bytesPerGB {
		t.Fatalf("expected clamp to 0 extra quota, got: %+v err=%v", upd3, err)
	}

	// 5. Re-add +200 GB in Nov cycle, then move to Dec cycle (2026-12-05) -> extra automatically expires
	if _, err := w.agg.addNodeCycleQuotaGBAt("vps-154", 200, now); err != nil {
		t.Fatal(err)
	}
	nextCycle := time.Date(2026, 12, 5, 10, 0, 0, 0, w.cst)
	nextCycStart := billingCycleStart(nextCycle, 4)
	if st.GetCycleExtraQuota("vps-154", nextCycStart) != 0 {
		t.Fatalf("expected extra quota to expire on next cycle %s", nextCycStart)
	}
	if err := st.SetCycleCalibration("vps-154", nextCycStart, 600*bytesPerGB); err != nil {
		t.Fatal(err)
	}
	w.checkNodeQuota(nd, nextCycle)
	if len(*msgs) != 3 || !strings.Contains((*msgs)[2], "80%") || strings.Contains((*msgs)[2], "含本期") || !strings.Contains((*msgs)[2], "/ 700 GB") {
		t.Fatalf("expected next cycle alert based on base 700 GB, got: %v", *msgs)
	}
}
