package engine

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"time"
)

// ShipSetupSQL builds the deterministic ship-registry schema, indexes and seed
// rows. The same SQL is fed to the real engine and the dumb reference in the
// differential test so both start from identical state.
func ShipSetupSQL(rng *rand.Rand, n int) string {
	var b strings.Builder
	b.WriteString(`CREATE TABLE ships (
  ship_id INTEGER PRIMARY KEY,
  name TEXT NOT NULL,
  imo TEXT NOT NULL UNIQUE,
  owner TEXT,
  flag TEXT,
  port TEXT,
  cert_expiry TEXT NOT NULL,
  tonnage REAL,
  status TEXT
);`)
	b.WriteString("CREATE INDEX idx_ships_flag ON ships(flag);")
	b.WriteString("CREATE INDEX idx_ships_expiry ON ships(cert_expiry);")
	b.WriteString("CREATE INDEX idx_ships_status ON ships(status);")

	prefixes := []string{"远洋", "海运", "东方", "长江", "珠江", "渤海", "南海", "中兴", "华海", "蓝鲸", "鲲鹏", "启航", "鹭江", "钱塘", "闽江", "舟山"}
	suffixes := []string{"之星", "号", "轮", "先锋", "勇士", "祥瑞", "远洋", "海运", "长风", "凌云"}
	owners := []string{"中海航运有限公司", "远洋运输集团", "华海运业股份公司", "闽江船务有限公司", "珠江海运集团", "渤海轮渡公司", "南海物流集团", "东方海外航运", "长江航运集团", "浙江远洋运输"}
	flags := []string{"中国", "巴拿马", "利比里亚", "马绍尔群岛", "新加坡", "中国香港", "希腊", "马耳他"}
	ports := []string{"上海", "宁波", "广州", "深圳", "青岛", "天津", "厦门", "大连", "舟山", "连云港"}
	statuses := []string{"active", "active", "active", "renewing", "detained", "under_repair"}

	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2027, 12, 31, 0, 0, 0, 0, time.UTC)
	spanDays := int(end.Sub(base).Hours() / 24)

	b.WriteString("INSERT INTO ships (ship_id,name,imo,owner,flag,port,cert_expiry,tonnage,status) VALUES ")
	for i := 1; i <= n; i++ {
		if i > 1 {
			b.WriteString(",")
		}
		name := fmt.Sprintf("%s%s%d", prefixes[rng.Intn(len(prefixes))], suffixes[rng.Intn(len(suffixes))], i)
		imo := fmt.Sprintf("IMO%07d", 1000000+i)
		owner := owners[rng.Intn(len(owners))]
		flag := flags[rng.Intn(len(flags))]
		port := ports[rng.Intn(len(ports))]
		// Roughly a fifth of certificates expire in 2025 (already expired by
		// the 2026-12 batch), some in 2026, the rest in 2027.
		var exp time.Time
		switch rng.Intn(100) {
		case 0, 1, 2, 3, 4: // 5% deep expired 2025
			exp = time.Date(2025, time.Month(1+rng.Intn(12)), 1+rng.Intn(27), 0, 0, 0, 0, time.UTC)
		case 5, 6, 7, 8, 9, 10, 11, 12: // 8% expired during 2026 before December
			exp = time.Date(2026, time.Month(1+rng.Intn(11)), 1+rng.Intn(27), 0, 0, 0, 0, time.UTC)
		default:
			days := rng.Intn(spanDays)
			exp = base.AddDate(0, 0, days)
			if exp.Year() < 2027 {
				exp = time.Date(2027, time.Month(1+rng.Intn(12)), 1+rng.Intn(27), 0, 0, 0, 0, time.UTC)
			}
		}
		expiry := exp.Format("2006-01-02")
		tonnage := mathRound1(300 + rng.Float64()*79700)
		status := statuses[rng.Intn(len(statuses))]
		fmt.Fprintf(&b, "(%d,%s,%s,%s,%s,%s,%s,%v,%s)",
			i, sqlQuote(name), sqlQuote(imo), sqlQuote(owner), sqlQuote(flag), sqlQuote(port),
			sqlQuote(expiry), tonnage, sqlQuote(status))
	}
	b.WriteString(";")
	return b.String()
}

func mathRound1(f float64) float64 {
	return float64(int64(f*10+0.5)) / 10
}

func sqlQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// SeedShips loads the deterministic ship registry into a fresh session.
func SeedShips(e *Engine, seed int64, n int) (*Session, error) {
	rng := rand.New(rand.NewSource(seed))
	sql := ShipSetupSQL(rng, n)
	s := e.CreateSession()
	r := e.ExecSQL(context.Background(), s, sql)
	if !r.OK {
		return s, fmt.Errorf("seed failed: %s (%s)", r.Error, r.Code)
	}
	return s, nil
}
