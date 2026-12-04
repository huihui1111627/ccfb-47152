package engine

import (
	"fmt"
	"math/rand"
)

// GenConfig controls deterministic random script generation.
type GenConfig struct {
	Seed   int64
	Ships  int
	Steps  int
	IDBase int64 // id space offset so concurrent sessions do not collide on inserts
}

type genCursorState struct {
	name      string
	open      bool
	hold      bool
	forUpdate bool
}

type scriptGen struct {
	rng     *rand.Rand
	ships   int
	idBase  int64
	spSeq   int
	curSeq  int
	insSeq  int
	inTx    bool
	sps     []string
	cursors map[string]*genCursorState
}

// GenerateScript produces the setup SQL (ship schema + data) and a deterministic
// sequence of single statements exercising savepoints, cursors and DML.
func GenerateScript(cfg GenConfig) (string, []string) {
	setupRng := rand.New(rand.NewSource(cfg.Seed*7919 + 13))
	setup := ShipSetupSQL(setupRng, cfg.Ships)
	g := &scriptGen{
		rng:     rand.New(rand.NewSource(cfg.Seed)),
		ships:   cfg.Ships,
		idBase:  cfg.IDBase,
		cursors: map[string]*genCursorState{},
	}
	if g.idBase == 0 {
		g.idBase = int64(cfg.Ships)
	}
	var stmts []string
	for i := 0; i < cfg.Steps; i++ {
		s := g.next()
		if s != "" {
			stmts = append(stmts, s)
		}
	}
	// Always finish with a full rollback so the harness can compare a clean
	// committed baseline dump afterwards.
	stmts = append(stmts, "ROLLBACK")
	return setup, stmts
}

func (g *scriptGen) next() string {
	for attempt := 0; attempt < 10; attempt++ {
		r := g.rng.Intn(100)
		switch {
		case !g.inTx && r < 26:
			return g.stmtBegin()
		case g.inTx && r < 12:
			return g.stmtSavepoint()
		case g.inTx && r < 22 && len(g.sps) > 0:
			return g.stmtRollbackTo()
		case g.inTx && r < 30 && len(g.sps) > 0:
			return g.stmtRelease()
		case g.inTx && r < 35:
			return g.stmtCommit()
		case g.inTx && r < 40:
			return g.stmtRollback()
		case r < 52:
			return g.stmtInsert()
		case r < 64:
			return g.stmtUpdate()
		case r < 70:
			return g.stmtDelete()
		case r < 78:
			return g.stmtSelect()
		case r < 84:
			return g.stmtDeclare()
		case r < 88 && g.hasDeclared():
			return g.stmtOpen()
		case r < 95 && g.hasOpenCursor():
			return g.stmtFetch()
		case r < 98 && g.hasOpenCursor():
			return g.stmtCurrentOf()
		case g.hasOpenCursor() || g.hasDeclared():
			return g.stmtClose()
		default:
			return g.stmtSelect()
		}
	}
	return g.stmtSelect()
}

func (g *scriptGen) stmtBegin() string {
	g.inTx = true
	return "BEGIN"
}

func (g *scriptGen) stmtSavepoint() string {
	g.spSeq++
	name := fmt.Sprintf("sp_%d", g.spSeq)
	g.sps = append(g.sps, name)
	return fmt.Sprintf("SAVEPOINT %s", name)
}

func (g *scriptGen) stmtRollbackTo() string {
	idx := g.rng.Intn(len(g.sps))
	name := g.sps[idx]
	// Mirror engine semantics: target frame survives, frames above vanish.
	g.sps = g.sps[:idx+1]
	return fmt.Sprintf("ROLLBACK TO SAVEPOINT %s", name)
}

func (g *scriptGen) stmtRelease() string {
	idx := g.rng.Intn(len(g.sps))
	name := g.sps[idx]
	// RELEASE removes the named frame and everything above it.
	g.sps = g.sps[:idx]
	return fmt.Sprintf("RELEASE SAVEPOINT %s", name)
}

func (g *scriptGen) stmtCommit() string {
	g.inTx = false
	g.sps = nil
	for name, c := range g.cursors {
		if !c.hold {
			delete(g.cursors, name)
		}
	}
	return "COMMIT"
}

func (g *scriptGen) stmtRollback() string {
	g.inTx = false
	g.sps = nil
	g.cursors = map[string]*genCursorState{}
	return "ROLLBACK"
}

func (g *scriptGen) randShipID() int64 { return int64(1 + g.rng.Intn(g.ships)) }

var genNames = []string{"海鲸", "远望", "长风", "安澜", "星瀚", "拓海", "铁锚", "浪花", "潮汐", "灯塔"}
var genOwners = []string{"测试航运甲公司", "测试航运乙公司", "环洋船务", "港湾运输"}
var genFlags = []string{"中国", "巴拿马", "利比里亚", "新加坡", "马绍尔群岛"}
var genPorts = []string{"上海", "宁波", "广州", "青岛", "厦门"}
var genStatus = []string{"active", "renewing", "detained", "under_repair"}

func (g *scriptGen) randDate() string {
	year := 2024 + g.rng.Intn(5) // 2024..2028
	month := 1 + g.rng.Intn(12)
	day := 1 + g.rng.Intn(27)
	return fmt.Sprintf("%04d-%02d-%02d", year, month, day)
}

func (g *scriptGen) randomShipValues() map[string]string {
	return map[string]string{
		"name":        sqlQuote(fmt.Sprintf("%s%d", genNames[g.rng.Intn(len(genNames))], g.insSeq)),
		"owner":       sqlQuote(genOwners[g.rng.Intn(len(genOwners))]),
		"flag":        sqlQuote(genFlags[g.rng.Intn(len(genFlags))]),
		"port":        sqlQuote(genPorts[g.rng.Intn(len(genPorts))]),
		"cert_expiry": sqlQuote(g.randDate()),
		"status":      sqlQuote(genStatus[g.rng.Intn(len(genStatus))]),
		"tonnage":     fmt.Sprintf("%.1f", 500+g.rng.Float64()*70000),
	}
}

func (g *scriptGen) stmtInsert() string {
	g.insSeq++
	useExisting := g.rng.Intn(100) < 10
	var id int64
	if useExisting {
		id = g.randShipID()
	} else {
		id = g.idBase + int64(g.insSeq)
	}
	vals := g.randomShipValues()
	imo := fmt.Sprintf("IMO%07d", 9000000+id)
	// Sometimes insert with an explicit column subset.
	full := g.rng.Intn(100) < 60
	if full {
		return fmt.Sprintf("INSERT INTO ships (ship_id,name,imo,owner,flag,port,cert_expiry,tonnage,status) VALUES (%d,%s,%s,%s,%s,%s,%s,%s,%s)",
			id, vals["name"], sqlQuote(imo), vals["owner"], vals["flag"], vals["port"], vals["cert_expiry"], vals["tonnage"], vals["status"])
	}
	cols := []string{"ship_id", "name", "imo", "flag", "cert_expiry", "tonnage"}
	vs := []string{fmt.Sprintf("%d", id), vals["name"], sqlQuote(imo), vals["flag"], vals["cert_expiry"], vals["tonnage"]}
	return fmt.Sprintf("INSERT INTO ships (%s) VALUES (%s)", joinStrings(cols, ","), joinStrings(vs, ","))
}

func (g *scriptGen) randomSetClause() string {
	cols := []string{"name", "owner", "flag", "port", "cert_expiry", "tonnage", "status"}
	c := cols[g.rng.Intn(len(cols))]
	vals := g.randomShipValues()
	switch c {
	case "tonnage":
		return fmt.Sprintf("tonnage = %.1f", 500+g.rng.Float64()*70000)
	case "cert_expiry":
		return "cert_expiry = " + vals["cert_expiry"]
	case "status":
		return "status = " + vals["status"]
	default:
		return c + " = " + vals[c]
	}
}

func (g *scriptGen) randomWhere() string {
	switch g.rng.Intn(8) {
	case 0:
		return fmt.Sprintf("ship_id = %d", g.randShipID())
	case 1:
		return "flag = " + sqlQuote(genFlags[g.rng.Intn(len(genFlags))])
	case 2:
		return "cert_expiry < " + sqlQuote("2026-12-05")
	case 3:
		return "cert_expiry > " + sqlQuote("2027-01-01")
	case 4:
		return fmt.Sprintf("tonnage >= %d AND tonnage <= %d", 1000+g.rng.Intn(40000), 40000+g.rng.Intn(40000))
	case 5:
		return "name LIKE " + sqlQuote("%"+genNames[g.rng.Intn(len(genNames))]+"%")
	case 6:
		return "status IN ('active','renewing')"
	default:
		return fmt.Sprintf("flag = %s OR ship_id = %d", sqlQuote(genFlags[g.rng.Intn(len(genFlags))]), g.randShipID())
	}
}

func (g *scriptGen) stmtUpdate() string {
	set := g.randomSetClause()
	if g.rng.Intn(100) < 25 {
		set += ", " + g.randomSetClause()
	}
	if g.rng.Intn(100) < 70 {
		return fmt.Sprintf("UPDATE ships SET %s WHERE ship_id = %d", set, g.randShipID())
	}
	return fmt.Sprintf("UPDATE ships SET %s WHERE %s", set, g.randomWhere())
}

func (g *scriptGen) stmtDelete() string {
	if g.rng.Intn(100) < 60 {
		return fmt.Sprintf("DELETE FROM ships WHERE ship_id = %d", g.randShipID())
	}
	return "DELETE FROM ships WHERE " + g.randomWhere()
}

func (g *scriptGen) randomSelectSQL() string {
	cols := "*"
	if g.rng.Intn(100) < 40 {
		cols = "ship_id, name, flag, cert_expiry, tonnage, status"
	}
	q := "SELECT " + cols + " FROM ships"
	if g.rng.Intn(100) < 70 {
		q += " WHERE " + g.randomWhere()
	}
	if g.rng.Intn(100) < 55 {
		orders := []string{"ship_id", "cert_expiry", "tonnage DESC", "flag, ship_id", "name ASC"}
		q += " ORDER BY " + orders[g.rng.Intn(len(orders))]
	}
	if g.rng.Intn(100) < 30 {
		lim := 1 + g.rng.Intn(20)
		q += fmt.Sprintf(" LIMIT %d", lim)
		if g.rng.Intn(100) < 40 {
			q += fmt.Sprintf(" OFFSET %d", g.rng.Intn(10))
		}
	}
	return q
}

func (g *scriptGen) stmtSelect() string {
	q := g.randomSelectSQL()
	if g.inTx && g.rng.Intn(100) < 12 {
		q += " FOR UPDATE"
	}
	if g.rng.Intn(100) < 5 {
		return "SHOW TABLES"
	}
	return q
}

func (g *scriptGen) stmtDeclare() string {
	g.curSeq++
	name := fmt.Sprintf("cur_%d", g.curSeq)
	hold := g.rng.Intn(100) < 15
	forUpdate := !hold && g.rng.Intn(100) < 45
	q := g.randomSelectSQL()
	if forUpdate {
		q += " FOR UPDATE"
	}
	g.cursors[name] = &genCursorState{name: name, open: false, hold: hold, forUpdate: forUpdate}
	scroll := g.rng.Intn(100) < 80
	var mods []string
	if scroll {
		mods = append(mods, "SCROLL")
	}
	if hold {
		mods = append(mods, "WITH HOLD")
	} else if g.rng.Intn(100) < 30 {
		mods = append(mods, "WITHOUT HOLD")
	}
	modStr := ""
	if len(mods) > 0 {
		modStr = joinStrings(mods, " ") + " "
	}
	return fmt.Sprintf("DECLARE %s %sCURSOR FOR %s", name, modStr, q)
}

func (g *scriptGen) hasDeclared() bool {
	for _, c := range g.cursors {
		if !c.open {
			return true
		}
	}
	return false
}

func (g *scriptGen) hasOpenCursor() bool {
	for _, c := range g.cursors {
		if c.open {
			return true
		}
	}
	return false
}

func (g *scriptGen) randomCursor(pred func(*genCursorState) bool) *genCursorState {
	var pool []*genCursorState
	for _, c := range g.cursors {
		if pred(c) {
			pool = append(pool, c)
		}
	}
	if len(pool) == 0 {
		return nil
	}
	return pool[g.rng.Intn(len(pool))]
}

func (g *scriptGen) stmtOpen() string {
	c := g.randomCursor(func(c *genCursorState) bool { return !c.open })
	if c == nil {
		return g.stmtSelect()
	}
	c.open = true
	return fmt.Sprintf("OPEN %s", c.name)
}

func (g *scriptGen) stmtFetch() string {
	c := g.randomCursor(func(c *genCursorState) bool { return c.open })
	if c == nil {
		return g.stmtSelect()
	}
	move := g.rng.Intn(100) < 25
	kw := "FETCH"
	if move {
		kw = "MOVE"
	}
	var dir string
	switch g.rng.Intn(100) {
	case 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27:
		dir = "NEXT"
	case 28, 29, 30, 31, 32, 33, 34, 35, 36, 37, 38, 39, 40:
		dir = "PRIOR"
	case 41, 42, 43, 44, 45:
		dir = "FIRST"
	case 46, 47, 48, 49, 50:
		dir = "LAST"
	case 51, 52, 53, 54, 55, 56, 57, 58, 59, 60, 61, 62, 63, 64, 65:
		dir = fmt.Sprintf("ABSOLUTE %d", 1+g.rng.Intn(g.ships+8))
	default:
		n := -4 + g.rng.Intn(11)
		dir = fmt.Sprintf("RELATIVE %d", n)
	}
	// Occasional fetch against a never-declared cursor to exercise errors.
	if g.rng.Intn(100) < 4 {
		return fmt.Sprintf("%s %s FROM cur_missing_%d", kw, dir, g.curSeq+1)
	}
	return fmt.Sprintf("%s %s FROM %s", kw, dir, c.name)
}

func (g *scriptGen) stmtCurrentOf() string {
	c := g.randomCursor(func(c *genCursorState) bool { return c.open })
	if c == nil {
		return g.stmtSelect()
	}
	if g.rng.Intn(100) < 55 {
		col := []string{"name", "flag", "port", "cert_expiry", "status"}[g.rng.Intn(5)]
		vals := g.randomShipValues()
		var v string
		switch col {
		case "cert_expiry":
			v = vals["cert_expiry"]
		case "status":
			v = vals["status"]
		case "flag":
			v = vals["flag"]
		case "port":
			v = vals["port"]
		default:
			v = vals["name"]
		}
		return fmt.Sprintf("UPDATE ships SET %s = %s WHERE CURRENT OF %s", col, v, c.name)
	}
	return fmt.Sprintf("DELETE FROM ships WHERE CURRENT OF %s", c.name)
}

func (g *scriptGen) stmtClose() string {
	c := g.randomCursor(func(c *genCursorState) bool { return c.open || !c.open })
	if c == nil {
		return g.stmtSelect()
	}
	delete(g.cursors, c.name)
	return fmt.Sprintf("CLOSE %s", c.name)
}
