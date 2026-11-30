package render

import (
	"strings"
	"testing"

	"netwatch/internal/model"
)

func TestClientTrafficAccountingNotes(t *testing.T) {
	since := "2026-12-01"
	clients := []model.ClientIPStat{{NodeID: "n", IP: "198.51.100.2", AccountingSince: since, TotalRx: 1024, TotalTx: 2048}}
	texts := []string{
		RenderOverviewText(model.OverviewView{ClientAccountingSince: since}),
		RenderNodeDetailText(model.NodeDetailView{ClientAccountingSince: since}),
		RenderClientsOnlyText(clients),
	}
	for _, text := range texts {
		for _, want := range []string{"自 2026-12-01 起", "代理端口数据包", "按日持久化", "UTC+8"} {
			if !strings.Contains(text, want) {
				t.Fatalf("missing %q: %s", want, text)
			}
		}
		if strings.Contains(text, "无 Clash API") {
			t.Fatal("obsolete accounting note")
		}
	}
}
