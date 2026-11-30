package store

import (
	"database/sql"
	"time"

	"netwatch/internal/model"
)

func applyEpochCounterDelta(tx *sql.Tx, nodeID, ip, epoch string, curRx, curTx, now int64) (int64, int64, error) {
	curRx = max(0, curRx)
	curTx = max(0, curTx)
	var oldEpoch string
	var lastRx, lastTx, lastUpdated int64
	err := tx.QueryRow(`SELECT epoch,last_rx,last_tx,updated_at FROM client_ip_counter_state WHERE node_id=? AND ip=?`, nodeID, ip).Scan(&oldEpoch, &lastRx, &lastTx, &lastUpdated)
	if err != nil && err != sql.ErrNoRows {
		return 0, 0, err
	}
	if err == sql.ErrNoRows || oldEpoch != epoch {
		_, err = tx.Exec(`INSERT INTO client_ip_counter_state(node_id,ip,epoch,last_rx,last_tx,updated_at) VALUES(?,?,?,?,?,?)
   ON CONFLICT(node_id,ip) DO UPDATE SET epoch=excluded.epoch,last_rx=excluded.last_rx,last_tx=excluded.last_tx,updated_at=excluded.updated_at`, nodeID, ip, epoch, curRx, curTx, now)
		return curRx, curTx, err
	}
	nextRx, nextTx := max(lastRx, curRx), max(lastTx, curTx)
	if nextRx != lastRx || nextTx != lastTx || now > lastUpdated {
		_, err = tx.Exec(`UPDATE client_ip_counter_state SET last_rx=?,last_tx=?,updated_at=? WHERE node_id=? AND ip=?`, nextRx, nextTx, max(lastUpdated, now), nodeID, ip)
	}
	return nextRx - lastRx, nextTx - lastTx, err
}

func (s *Store) GetClientAccountingSince() string {
	var since string
	_ = s.db.QueryRow(`SELECT value FROM meta WHERE key='client_traffic_v2_since'`).Scan(&since)
	return since
}

func (s *Store) GetClientsSince(nodeID, startDate string, limit int) ([]model.ClientIPStat, error) {
	rows, err := s.db.Query(`WITH daily AS (
  SELECT node_id,ip,SUM(rx_bytes) AS rx,SUM(tx_bytes) AS tx
  FROM client_ip_daily WHERE (?='' OR node_id=?) AND date>=?
   AND (?<>'' OR node_id NOT IN (SELECT node_id FROM retired_nodes)) GROUP BY node_id,ip
 ), live AS (
  SELECT * FROM client_ip_live WHERE (?='' OR node_id=?)
   AND (?<>'' OR node_id NOT IN (SELECT node_id FROM retired_nodes))
 ), keys AS (SELECT node_id,ip FROM daily UNION SELECT node_id,ip FROM live WHERE active_conns>0 OR ?='')
 SELECT k.node_id,k.ip,COALESCE(l.active_conns,0),COALESCE(l.rx_bps,0),COALESCE(l.tx_bps,0),
  COALESCE(d.rx,0),COALESCE(d.tx,0),COALESCE(l.last_seen,0)
 FROM keys k LEFT JOIN daily d ON d.node_id=k.node_id AND d.ip=k.ip
 LEFT JOIN live l ON l.node_id=k.node_id AND l.ip=k.ip
 ORDER BY COALESCE(l.active_conns,0) DESC,(COALESCE(d.rx,0)+COALESCE(d.tx,0)) DESC,COALESCE(l.last_seen,0) DESC LIMIT ?`, nodeID, nodeID, startDate, nodeID, nodeID, nodeID, nodeID, startDate, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.ClientIPStat
	for rows.Next() {
		var c model.ClientIPStat
		var ts int64
		if err := rows.Scan(&c.NodeID, &c.IP, &c.ActiveConns, &c.RxBps, &c.TxBps, &c.TotalRx, &c.TotalTx, &ts); err != nil {
			return nil, err
		}
		c.LastSeen = time.Unix(ts, 0)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) GetClientDailyTraffic(nodeID, ip string, days int) ([]model.DailyTraffic, error) {
	if days <= 0 {
		return nil, nil
	}
	now := time.Now().In(cstZone)
	start := now.AddDate(0, 0, 1-days).Format("2006-01-02")
	rows, err := s.db.Query(`SELECT date,rx_bytes,tx_bytes FROM client_ip_daily WHERE node_id=? AND ip=? AND date>=? AND date<=? ORDER BY date`, nodeID, ip, start, now.Format("2006-01-02"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	dates := map[string]model.DailyTraffic{}
	for rows.Next() {
		var d model.DailyTraffic
		if err := rows.Scan(&d.Date, &d.RxBytes, &d.TxBytes); err != nil {
			return nil, err
		}
		dates[d.Date] = d
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]model.DailyTraffic, 0, days)
	for i := days - 1; i >= 0; i-- {
		date := now.AddDate(0, 0, -i).Format("2006-01-02")
		d := dates[date]
		d.Date = date
		out = append(out, d)
	}
	return out, nil
}
