package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"netwatch/internal/collector"
	"netwatch/internal/config"
	"netwatch/internal/model"
)

type shutdownPacketCounter struct{ started, closed bool }

func (p *shutdownPacketCounter) Start(context.Context) error { p.started = true; return nil }
func (*shutdownPacketCounter) UpdatePorts([]int)             {}
func (*shutdownPacketCounter) Snapshot() collector.PacketSnapshot {
	return collector.PacketSnapshot{Epoch: "final", Entries: map[string]collector.IPTrafficCounter{"198.51.100.2": {Qualified: true, RxBytes: 123, TxBytes: 456}}}
}
func (p *shutdownPacketCounter) Close() error { p.closed = true; return nil }

func TestRunnerShutdownFlushesFinalPacketCounters(t *testing.T) {
	var count atomic.Int64
	var final atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var report model.AgentReport
		if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		count.Add(1)
		if report.ClientTrafficEpoch == "final" && len(report.Clients) == 1 && report.Clients[0].SessionRx == 123 && report.Clients[0].SessionTx == 456 {
			final.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	cfg := &config.Config{MasterURL: srv.URL, LocalCollector: config.LocalCollect{NodeID: "n1", IntervalSec: 30}}
	pc := &shutdownPacketCounter{}
	runner := &Runner{cfg: cfg, col: collector.New(collector.Options{NodeID: "n1", PacketCounter: pc}), client: srv.Client(), maxQueue: 120, nextRetryAt: time.Now().Add(time.Hour)}
	for i := 0; i < maxFlushPerTick+1; i++ {
		runner.enqueue(model.AgentReport{NodeID: "n1", Timestamp: time.Now()})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	runner.Run(ctx)
	if !pc.started || !pc.closed || !final.Load() || count.Load() != maxFlushPerTick+2 || runner.queueLen() != 0 {
		t.Fatalf("started=%v closed=%v final=%v count=%d queued=%d", pc.started, pc.closed, final.Load(), count.Load(), runner.queueLen())
	}
}
