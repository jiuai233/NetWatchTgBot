package render

import (
	"strings"
	"testing"
	"time"

	"netwatch/internal/model"
)

func TestNodeStatusDistinguishesAgentOnlineAndProxyBlocked(t *testing.T) {
	view := model.OverviewView{
		Title:       "NetWatch",
		PeriodLabel: "本月",
		GeneratedAt: time.Now(),
		Nodes: []model.NodeSummary{
			{ID: "n-ok", Name: "142", Host: "1.1.1.1", Online: true, ProxyState: "ok", GDLatencyMs: 108},
			{ID: "n-down", Name: "144", Host: "2.2.2.2", Online: true, ProxyState: "down", GDLatencyMs: 0, GDLossPct: 100, GDProbeCount: 5, GDOkCount: 0},
			{ID: "n-slow", Name: "154", Host: "3.3.3.3", Online: true, ProxyState: "slow", GDLatencyMs: 199, GDLossPct: 25},
			{ID: "n-unk", Name: "new", Host: "4.4.4.4", Online: true, ProxyState: "unknown"},
			{ID: "n-off", Name: "off", Host: "5.5.5.5", Online: false},
		},
	}

	txt := RenderOverviewText(view)
	for _, want := range []string{
		"🟢 广东 <code>108ms</code>",
		"🔴 广东 <code>不可用 (Agent在线·广东阻断)</code>",
		"🟡 广东 <code>199ms (丢包25%)</code>",
		"⚪ 广东 <code>待测 (仅Agent在线)</code>",
		"🔴 广东 <code>Agent 离线</code>",
	} {
		if !strings.Contains(txt, want) {
			t.Fatalf("expected %q in rendered text:\n%s", want, txt)
		}
	}
}

func TestRenderExtraQuotaText(t *testing.T) {
	const gb = int64(1024 * 1024 * 1024)
	nodeWithExtra := model.NodeSummary{
		ID:              "vps-154",
		Name:            "154 美国洛杉矶",
		Host:            "154.40.34.207",
		Online:          true,
		ProxyState:      "ok",
		GDLatencyMs:     150,
		QuotaBytes:      900 * gb,
		ExtraQuotaBytes: 200 * gb,
		UsedBytes:       700 * gb,
		ResetDay:        4,
		ExpireDate:      "2026-12-04",
	}
	nodeBaseOnly := model.NodeSummary{
		ID:          "vps-142",
		Name:        "142 日本",
		Host:        "142.91.108.4",
		Online:      true,
		ProxyState:  "ok",
		GDLatencyMs: 60,
		QuotaBytes:  500 * gb,
		UsedBytes:   100 * gb,
		ResetDay:    1,
		ExpireDate:  "2026-12-01",
	}

	ovTxt := RenderOverviewText(model.OverviewView{
		Title:       "NetWatch",
		PeriodLabel: "本月",
		GeneratedAt: time.Now(),
		Nodes:       []model.NodeSummary{nodeWithExtra, nodeBaseOnly},
	})
	if !strings.Contains(ovTxt, "含本期 +200 GB") || !strings.Contains(ovTxt, "900.00 GB") {
		t.Fatalf("expected extra quota note in overview:\n%s", ovTxt)
	}

	detTxt := RenderNodeDetailText(model.NodeDetailView{
		Node:        nodeWithExtra,
		WindowLabel: "24 小时",
		GeneratedAt: time.Now(),
	})
	if !strings.Contains(detTxt, "含本期 +200 GB") || !strings.Contains(detTxt, "900.00 GB") {
		t.Fatalf("expected extra quota note in detail:\n%s", detTxt)
	}

	detBaseTxt := RenderNodeDetailText(model.NodeDetailView{
		Node:        nodeBaseOnly,
		WindowLabel: "24 小时",
		GeneratedAt: time.Now(),
	})
	if strings.Contains(detBaseTxt, "含本期") {
		t.Fatalf("unexpected extra quota note when ExtraQuotaBytes=0:\n%s", detBaseTxt)
	}
}
