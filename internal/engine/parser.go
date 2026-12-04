package engine

import (
	"fmt"
	"strings"
)

type parseError struct{ msg string }

func (e *parseError) Error() string { return e.msg }

func perr(format string, args ...any) error {
	return &parseError{msg: fmt.Sprintf(format, args...)}
}

type parser struct {
	toks []token
	pos  int
}

// Parse parses one or more semicolon-separated statements.
func Parse(sql string) ([]Stmt, error) {
	toks, err := tokenize(sql)
	if err != nil {
		return nil, &parseError{msg: err.Error()}
	}
	p := &parser{toks: toks}
	var stmts []Stmt
	for {
		p.skipSemicolons()
		if p.cur().kind == tokEOF {
			break
		}
		st, err := p.parseStmt()
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, st)
		// A statement may be followed by ';'. If the next token is not ';'
		// and not EOF, the statement parser should have consumed everything
		// it owns; anything leftover is reported.
		if p.cur().kind == tokOp && p.cur().text == ";" {
			p.next()
			continue
		}
		if p.cur().kind != tokEOF {
			return nil, perr("语法错误: 语句后有多余的 token %q (位置 %d)", p.cur().text, p.cur().pos)
		}
	}
	if len(stmts) == 0 {
		return nil, perr("空语句")
	}
	return stmts, nil
}

func (p *parser) cur() token {
	if p.pos >= len(p.toks) {
		return token{kind: tokEOF}
	}
	return p.toks[p.pos]
}

func (p *parser) next() token {
	t := p.cur()
	if p.pos < len(p.toks) {
		p.pos++
	}
	return t
}

func (p *parser) skipSemicolons() {
	for p.cur().kind == tokOp && p.cur().text == ";" {
		p.next()
	}
}

// word returns true if the current token is an identifier matching one of the
// given keywords (case-insensitive). It does NOT consume.
func (p *parser) wordIs(words ...string) bool {
	t := p.cur()
	if t.kind != tokIdent {
		return false
	}
	return isKeyword(t.text, words...)
}

// eatWord consumes the current token if it matches one of words.
func (p *parser) eatWord(words ...string) bool {
	if p.wordIs(words...) {
		p.next()
		return true
	}
	return false
}

func (p *parser) expectWord(words ...string) error {
	if !p.eatWord(words...) {
		return perr("语法错误: 期望 %s, 实际是 %q (位置 %d)", strings.Join(words, "/"), p.cur().text, p.cur().pos)
	}
	return nil
}

func (p *parser) expectPunct(s string) error {
	t := p.cur()
	if t.kind != tokOp || t.text != s {
		return perr("语法错误: 期望 %q, 实际是 %q (位置 %d)", s, t.text, t.pos)
	}
	p.next()
	return nil
}

func (p *parser) parseIdent() (string, error) {
	t := p.cur()
	if t.kind != tokIdent {
		return "", perr("语法错误: 需要标识符, 实际是 %q (位置 %d)", t.text, t.pos)
	}
	p.next()
	return t.text, nil
}

func (p *parser) parseStmt() (Stmt, error) {
	t := p.cur()
	if t.kind != tokIdent {
		return nil, perr("语法错误: 语句应以关键字开头, 实际是 %q (位置 %d)", t.text, t.pos)
	}
	u := upperASCII(t.text)
	switch u {
	case "CREATE":
		return p.parseCreate()
	case "INSERT":
		return p.parseInsert()
	case "UPDATE":
		return p.parseUpdate()
	case "DELETE":
		return p.parseDelete()
	case "SELECT":
		return p.parseSelect()
	case "BEGIN":
		p.next()
		p.eatWord("WORK", "TRANSACTION")
		return &BeginStmt{}, nil
	case "START":
		p.next()
		if err := p.expectWord("TRANSACTION"); err != nil {
			return nil, err
		}
		return &BeginStmt{}, nil
	case "COMMIT":
		p.next()
		p.eatWord("WORK", "TRANSACTION")
		return &CommitStmt{}, nil
	case "END":
		// END (and END TRANSACTION) is accepted as COMMIT.
		p.next()
		p.eatWord("TRANSACTION")
		return &CommitStmt{}, nil
	case "ROLLBACK":
		return p.parseRollback()
	case "SAVEPOINT":
		p.next()
		name, err := p.parseIdent()
		if err != nil {
			return nil, err
		}
		return &SavepointStmt{Name: name}, nil
	case "SAVE":
		p.next()
		if err := p.expectWord("TRANSACTION"); err != nil {
			return nil, err
		}
		name, err := p.parseIdent()
		if err != nil {
			return nil, err
		}
		return &SavepointStmt{Name: name}, nil
	case "RELEASE":
		p.next()
		p.eatWord("SAVEPOINT")
		name, err := p.parseIdent()
		if err != nil {
			return nil, err
		}
		return &ReleaseStmt{Name: name}, nil
	case "DECLARE":
		return p.parseDeclare()
	case "OPEN":
		p.next()
		name, err := p.parseIdent()
		if err != nil {
			return nil, err
		}
		return &OpenStmt{Name: name}, nil
	case "FETCH":
		return p.parseFetchLike(true)
	case "MOVE":
		return p.parseFetchLike(false)
	case "CLOSE":
		p.next()
		name, err := p.parseIdent()
		if err != nil {
			return nil, err
		}
		return &CloseStmt{Name: name}, nil
	case "SHOW":
		p.next()
		if p.eatWord("TABLES") {
			return &ShowTablesStmt{}, nil
		}
		return nil, perr("暂不支持的 SHOW 语句 (位置 %d)", t.pos)
	case "DROP":
		return p.parseDrop()
	default:
		return nil, perr("不支持的 SQL 语句: %s (位置 %d)", u, t.pos)
	}
}

// ---------- DDL parsing ----------

func (p *parser) parseCreate() (Stmt, error) {
	p.next() // CREATE
	unique := false
	if p.eatWord("UNIQUE") {
		unique = true
	}
	if p.wordIs("INDEX") {
		return p.parseCreateIndex(unique)
	}
	if p.wordIs("TABLE") {
		if unique {
			return nil, perr("UNIQUE 只能用于索引")
		}
		return p.parseCreateTable()
	}
	if p.wordIs("VIEW") {
		return nil, perr("本数据库不支持 VIEW")
	}
	return nil, perr("语法错误: CREATE 后应为 TABLE 或 INDEX (位置 %d)", p.cur().pos)
}

func (p *parser) parseCreateTable() (Stmt, error) {
	p.next() // TABLE
	ifNotExists := false
	if p.eatWord("IF") {
		if err := p.expectWord("NOT", "EXISTS"); err != nil {
			return nil, err
		}
		ifNotExists = true
	}
	name, err := p.parseIdent()
	if err != nil {
		return nil, err
	}
	if err := p.expectPunct("("); err != nil {
		return nil, err
	}
	var cols []*ColDef
	for {
		if p.cur().kind == tokOp && p.cur().text == ")" {
			break
		}
		cd, err := p.parseColDef()
		if err != nil {
			return nil, err
		}
		cols = append(cols, cd)
		if p.cur().kind == tokOp && p.cur().text == "," {
			p.next()
			continue
		}
		break
	}
	if err := p.expectPunct(")"); err != nil {
		return nil, err
	}
	return &CreateTableStmt{Name: name, IfNotExists: ifNotExists, Cols: cols}, nil
}

var typeWords = map[string]bool{
	"INT": true, "INTEGER": true, "BIGINT": true, "SMALLINT": true, "TINYINT": true,
	"REAL": true, "DOUBLE": true, "PRECISION": true, "FLOAT": true, "NUMERIC": true, "DECIMAL": true,
	"TEXT": true, "VARCHAR": true, "CHAR": true, "CHARACTER": true, "STRING": true, "CLOB": true,
	"DATE": true, "DATETIME": true, "TIMESTAMP": true,
	"BOOL": true, "BOOLEAN": true,
}

func (p *parser) parseColDef() (*ColDef, error) {
	name, err := p.parseIdent()
	if err != nil {
		return nil, err
	}
	// Type name: gather consecutive type keywords, optionally followed by (n).
	var typeParts []string
	for p.cur().kind == tokIdent && typeWords[upperASCII(p.cur().text)] {
		typeParts = append(typeParts, upperASCII(p.cur().text))
		p.next()
		if p.cur().kind == tokOp && p.cur().text == "(" {
			p.next()
			if p.cur().kind == tokNumber {
				p.next()
			}
			if err := p.expectPunct(")"); err != nil {
				return nil, err
			}
		}
		// DOUBLE PRECISION / CHARACTER VARYING may continue.
		if p.cur().kind == tokIdent && typeWords[upperASCII(p.cur().text)] {
			continue
		}
		break
	}
	typeText := strings.Join(typeParts, " ")
	cd := &ColDef{Name: name, TypeText: typeText, Type: parseColType(typeText)}
	// Constraints.
	for {
		u := upperASCII(p.cur().text)
		switch {
		case p.eatWord("PRIMARY"):
			if err := p.expectWord("KEY"); err != nil {
				return nil, err
			}
			cd.PK = true
		case p.eatWord("NOT"):
			if err := p.expectWord("NULL"); err != nil {
				return nil, err
			}
			cd.NotNull = true
		case p.eatWord("NULL"):
			// bare NULL is allowed (nullable)
		case p.eatWord("UNIQUE"):
			cd.Unique = true
		case p.eatWord("DEFAULT"):
			expr, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			lit, ok := expr.(*LitExpr)
			if !ok {
				return nil, perr("列 DEFAULT 只支持字面量")
			}
			cd.Default = normalizeLiteral(lit.Val)
			cd.HasDefault = true
		default:
			_ = u
			return cd, nil
		}
	}
}

func (p *parser) parseCreateIndex(unique bool) (Stmt, error) {
	p.next() // INDEX
	ifNotExists := false
	if p.eatWord("IF") {
		if err := p.expectWord("NOT", "EXISTS"); err != nil {
			return nil, err
		}
		ifNotExists = true
	}
	name, err := p.parseIdent()
	if err != nil {
		return nil, err
	}
	if err := p.expectWord("ON"); err != nil {
		return nil, err
	}
	table, err := p.parseIdent()
	if err != nil {
		return nil, err
	}
	if err := p.expectPunct("("); err != nil {
		return nil, err
	}
	var cols []string
	for {
		col, err := p.parseIdent()
		if err != nil {
			return nil, err
		}
		cols = append(cols, col)
		// optional ASC/DESC
		p.eatWord("ASC", "DESC")
		if p.cur().kind == tokOp && p.cur().text == "," {
			p.next()
			continue
		}
		break
	}
	if err := p.expectPunct(")"); err != nil {
		return nil, err
	}
	return &CreateIndexStmt{Name: name, Table: table, Unique: unique, IfNotExists: ifNotExists, Cols: cols}, nil
}

func (p *parser) parseDrop() (Stmt, error) {
	p.next() // DROP
	if p.eatWord("TABLE") {
		ifExists := false
		if p.eatWord("IF") {
			if err := p.expectWord("EXISTS"); err != nil {
				return nil, err
			}
			ifExists = true
		}
		name, err := p.parseIdent()
		if err != nil {
			return nil, err
		}
		return &DropTableStmt{Name: name, IfExists: ifExists}, nil
	}
	if p.eatWord("INDEX") {
		ifExists := false
		if p.eatWord("IF") {
			if err := p.expectWord("EXISTS"); err != nil {
				return nil, err
			}
			ifExists = true
		}
		name, err := p.parseIdent()
		if err != nil {
			return nil, err
		}
		return &DropIndexStmt{Name: name, IfExists: ifExists}, nil
	}
	return nil, perr("语法错误: DROP 后应为 TABLE 或 INDEX (位置 %d)", p.cur().pos)
}

// ---------- DML parsing ----------

func (p *parser) parseInsert() (Stmt, error) {
	p.next() // INSERT
	if err := p.expectWord("INTO"); err != nil {
		return nil, err
	}
	table, err := p.parseIdent()
	if err != nil {
		return nil, err
	}
	var cols []string
	if p.cur().kind == tokOp && p.cur().text == "(" {
		// Could be column list or the first VALUES row; column list contains
		// identifiers, so peek: parse as column list if contents are idents.
		p.next()
		for {
			c, err := p.parseIdent()
			if err != nil {
				return nil, err
			}
			cols = append(cols, c)
			if p.cur().kind == tokOp && p.cur().text == "," {
				p.next()
				continue
			}
			break
		}
		if err := p.expectPunct(")"); err != nil {
			return nil, err
		}
	}
	if err := p.expectWord("VALUES"); err != nil {
		return nil, err
	}
	var rows [][]Expr
	for {
		if err := p.expectPunct("("); err != nil {
			return nil, err
		}
		var row []Expr
		for {
			if p.wordIs("DEFAULT") {
				p.next()
				row = append(row, &DefaultExpr{})
			} else {
				e, err := p.parseExpr()
				if err != nil {
					return nil, err
				}
				row = append(row, e)
			}
			if p.cur().kind == tokOp && p.cur().text == "," {
				p.next()
				continue
			}
			break
		}
		if err := p.expectPunct(")"); err != nil {
			return nil, err
		}
		rows = append(rows, row)
		if p.cur().kind == tokOp && p.cur().text == "," {
			p.next()
			continue
		}
		break
	}
	return &InsertStmt{Table: table, Cols: cols, Rows: rows}, nil
}

func (p *parser) parseUpdate() (Stmt, error) {
	p.next() // UPDATE
	table, err := p.parseIdent()
	if err != nil {
		return nil, err
	}
	if err := p.expectWord("SET"); err != nil {
		return nil, err
	}
	var sets []SetItem
	for {
		col, err := p.parseIdent()
		if err != nil {
			return nil, err
		}
		if err := p.expectPunct("="); err != nil {
			return nil, err
		}
		var e Expr
		if p.wordIs("DEFAULT") {
			p.next()
			e = &DefaultExpr{}
		} else {
			e, err = p.parseExpr()
			if err != nil {
				return nil, err
			}
		}
		sets = append(sets, SetItem{Col: col, Val: e})
		if p.cur().kind == tokOp && p.cur().text == "," {
			p.next()
			continue
		}
		break
	}
	st := &UpdateStmt{Table: table, Set: sets}
	if p.eatWord("WHERE") {
		if p.wordIs("CURRENT") {
			name, err := p.parseCurrentOf()
			if err != nil {
				return nil, err
			}
			st.CurrentOf = name
		} else {
			st.Where, err = p.parseExpr()
			if err != nil {
				return nil, err
			}
		}
	}
	return st, nil
}

func (p *parser) parseCurrentOf() (string, error) {
	if err := p.expectWord("CURRENT"); err != nil {
		return "", err
	}
	if err := p.expectWord("OF"); err != nil {
		return "", err
	}
	return p.parseIdent()
}

func (p *parser) parseDelete() (Stmt, error) {
	p.next() // DELETE
	if err := p.expectWord("FROM"); err != nil {
		return nil, err
	}
	table, err := p.parseIdent()
	if err != nil {
		return nil, err
	}
	st := &DeleteStmt{Table: table}
	if p.eatWord("WHERE") {
		if p.wordIs("CURRENT") {
			st.CurrentOf, err = p.parseCurrentOf()
			if err != nil {
				return nil, err
			}
		} else {
			st.Where, err = p.parseExpr()
			if err != nil {
				return nil, err
			}
		}
	}
	return st, nil
}

// ---------- SELECT parsing ----------

func (p *parser) parseSelect() (*SelectStmt, error) {
	p.next() // SELECT
	st := &SelectStmt{}
	if p.eatWord("DISTINCT") {
		st.Distinct = true
	}
	// select list
	for {
		t := p.cur()
		if t.kind == tokOp && t.text == "*" {
			p.next()
			st.Select = append(st.Select, &StarExpr{})
		} else if t.kind == tokIdent && p.peekTokenIsOp(".") {
			// t.*
			name := t.text
			p.next()
			p.next() // '.'
			if p.cur().kind == tokOp && p.cur().text == "*" {
				p.next()
				st.Select = append(st.Select, &StarExpr{Table: name})
			} else {
				col, err := p.parseIdent()
				if err != nil {
					return nil, err
				}
				st.Select = append(st.Select, &ColExpr{Name: name + "." + col})
			}
		} else {
			e, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			if p.eatWord("AS") {
				alias, err := p.parseIdent()
				if err != nil {
					return nil, err
				}
				e = &aliasExpr{E: e, Alias: alias}
			}
			st.Select = append(st.Select, e)
		}
		if p.cur().kind == tokOp && p.cur().text == "," {
			p.next()
			continue
		}
		break
	}
	if err := p.expectWord("FROM"); err != nil {
		return nil, err
	}
	table, err := p.parseIdent()
	if err != nil {
		return nil, err
	}
	st.Table = table
	if p.eatWord("WHERE") {
		st.Where, err = p.parseExpr()
		if err != nil {
			return nil, err
		}
	}
	if p.eatWord("ORDER") {
		if err := p.expectWord("BY"); err != nil {
			return nil, err
		}
		for {
			e, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			desc := false
			if p.eatWord("DESC") {
				desc = true
			} else {
				p.eatWord("ASC")
			}
			st.Order = append(st.Order, OrderItem{Col: e, Desc: desc})
			if p.cur().kind == tokOp && p.cur().text == "," {
				p.next()
				continue
			}
			break
		}
	}
	if p.wordIs("LIMIT") {
		p.next()
		n, err := p.parseNumberLiteral()
		if err != nil {
			return nil, err
		}
		st.Limit = &n
		if p.eatWord("OFFSET") {
			st.Offset, err = p.parseNumberLiteral()
			if err != nil {
				return nil, err
			}
		}
	} else if p.eatWord("OFFSET") {
		st.Offset, err = p.parseNumberLiteral()
		if err != nil {
			return nil, err
		}
	}
	if p.eatWord("FOR") {
		if err := p.expectWord("UPDATE"); err != nil {
			return nil, err
		}
		st.ForUpdate = true
		// optional OF table/list — consumed and ignored (row locks are taken
		// for every fetched row regardless).
		if p.eatWord("OF") {
			for p.cur().kind == tokIdent {
				p.next()
				if p.cur().kind == tokOp && p.cur().text == "," {
					p.next()
					continue
				}
				break
			}
		}
	}
	return st, nil
}

// aliasExpr wraps a select expression with an output alias.
type aliasExpr struct {
	E     Expr
	Alias string
}

func (*aliasExpr) exprNode() {}

func (p *parser) peekTokenIsOp(op string) bool {
	if p.pos+1 >= len(p.toks) {
		return false
	}
	t := p.toks[p.pos+1]
	return t.kind == tokOp && t.text == op
}

func (p *parser) parseNumberLiteral() (int64, error) {
	t := p.cur()
	if t.kind != tokNumber {
		return 0, perr("语法错误: 期望数字, 实际是 %q (位置 %d)", t.text, t.pos)
	}
	p.next()
	switch n := t.num.(type) {
	case int64:
		return n, nil
	case float64:
		return int64(n), nil
	default:
		return 0, perr("无效数字 %q", t.text)
	}
}

// peekIsNumber reports whether the token after the current one is a number.
func (p *parser) peekIsNumber() bool {
	if p.pos+1 >= len(p.toks) {
		return false
	}
	return p.toks[p.pos+1].kind == tokNumber
}

// parseSignedNumber parses an optional sign followed by an integer literal
// (used by FETCH ABSOLUTE/RELATIVE with negative offsets).
func (p *parser) parseSignedNumber() (int64, error) {
	sign := int64(1)
	if p.cur().kind == tokOp && (p.cur().text == "-" || p.cur().text == "+") {
		if p.cur().text == "-" {
			sign = -1
		}
		p.next()
	}
	n, err := p.parseNumberLiteral()
	if err != nil {
		return 0, err
	}
	return sign * n, nil
}

// ---------- transaction / cursor control parsing ----------

func (p *parser) parseRollback() (Stmt, error) {
	p.next() // ROLLBACK
	p.eatWord("WORK", "TRANSACTION")
	st := &RollbackStmt{}
	if p.eatWord("TO") {
		p.eatWord("SAVEPOINT")
		name, err := p.parseIdent()
		if err != nil {
			return nil, err
		}
		st.ToSavepoint = name
	}
	return st, nil
}

func (p *parser) parseDeclare() (Stmt, error) {
	p.next() // DECLARE
	name, err := p.parseIdent()
	if err != nil {
		return nil, err
	}
	d := &DeclareStmt{Name: name, Scroll: true} // all cursors are scrollable
	for {
		switch {
		case p.eatWord("SCROLL"):
			d.Scroll = true
		case p.eatWord("NO"):
			if err := p.expectWord("SCROLL"); err != nil {
				return nil, err
			}
			d.Scroll = false
		case p.eatWord("CURSOR"):
			// continue to hold modifiers / FOR
		case p.eatWord("WITH"):
			if err := p.expectWord("HOLD"); err != nil {
				return nil, err
			}
			d.Hold = true
		case p.eatWord("WITHOUT"):
			if err := p.expectWord("HOLD"); err != nil {
				return nil, err
			}
			d.Hold = false
		case p.eatWord("FOR"):
			sel, err := p.parseSelect()
			if err != nil {
				return nil, err
			}
			d.Select = sel
			return d, nil
		default:
			return nil, perr("DECLARE 语法错误: 意外的 token %q (位置 %d)", p.cur().text, p.cur().pos)
		}
	}
}

func (p *parser) parseFetchLike(isFetch bool) (Stmt, error) {
	kw := "FETCH"
	if !isFetch {
		kw = "MOVE"
	}
	p.next() // FETCH / MOVE
	fs := &FetchStmt{}
	// Direction keyword?
	switch {
	case p.eatWord("NEXT"):
		fs.Dir = DirNext
	case p.eatWord("PRIOR"):
		fs.Dir = DirPrior
	case p.eatWord("FIRST"):
		fs.Dir = DirFirst
	case p.eatWord("LAST"):
		fs.Dir = DirLast
	case p.eatWord("ABSOLUTE"):
		fs.Dir = DirAbs
		n, err := p.parseSignedNumber()
		if err != nil {
			return nil, err
		}
		fs.N = n
	case p.eatWord("RELATIVE"):
		fs.Dir = DirRel
		n, err := p.parseSignedNumber()
		if err != nil {
			return nil, err
		}
		fs.N = n
	case p.cur().kind == tokNumber || (p.cur().kind == tokOp && (p.cur().text == "-" || p.cur().text == "+") && p.peekIsNumber()):
		// FETCH n FROM c  -> RELATIVE n (one destination row)
		n, err := p.parseSignedNumber()
		if err != nil {
			return nil, err
		}
		fs.Dir = DirRel
		fs.N = n
	default:
		fs.Dir = DirNext
	}
	// Optional count for NEXT/PRIOR/FIRST/LAST forms is accepted but our
	// contract returns exactly one row per statement; a trailing number after
	// the direction is interpreted as RELATIVE offset.
	if (fs.Dir == DirNext || fs.Dir == DirPrior || fs.Dir == DirFirst || fs.Dir == DirLast) && p.cur().kind == tokNumber {
		n, err := p.parseNumberLiteral()
		if err != nil {
			return nil, err
		}
		fs.Dir = DirRel
		if fs.Dir == DirPrior {
			fs.N = -n
		} else {
			fs.N = n
		}
	}
	p.eatWord("FROM", "IN")
	name, err := p.parseIdent()
	if err != nil {
		return nil, fmt.Errorf("%s 需要游标名: %w", kw, err)
	}
	fs.Name = name
	if isFetch {
		return fs, nil
	}
	return &MoveStmt{Name: fs.Name, Dir: fs.Dir, N: fs.N}, nil
}

// ---------- expression parsing ----------

func (p *parser) parseExpr() (Expr, error) {
	return p.parseOr()
}

func (p *parser) parseOr() (Expr, error) {
	l, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.eatWord("OR") {
		r, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		l = &BinExpr{Op: "OR", L: l, R: r}
	}
	return l, nil
}

func (p *parser) parseAnd() (Expr, error) {
	l, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	for p.eatWord("AND") {
		r, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		l = &BinExpr{Op: "AND", L: l, R: r}
	}
	return l, nil
}

func (p *parser) parseNot() (Expr, error) {
	if p.eatWord("NOT") {
		e, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		return &UnaryExpr{Op: "NOT", E: e}, nil
	}
	return p.parseComparison()
}

func (p *parser) parseComparison() (Expr, error) {
	l, err := p.parseAdditive()
	if err != nil {
		return nil, err
	}
	// NOT LIKE / NOT IN / IS NOT NULL
	negated := false
	if p.wordIs("NOT") && (p.peekWord("LIKE") || p.peekWord("IN")) {
		p.next()
		negated = true
	}
	t := p.cur()
	switch {
	case t.kind == tokOp && isCmpOp(t.text):
		op := t.text
		p.next()
		r, err := p.parseAdditive()
		if err != nil {
			return nil, err
		}
		return &BinExpr{Op: normalizeCmp(op), L: l, R: r}, nil
	case p.eatWord("LIKE"):
		pat, err := p.parseAdditive()
		if err != nil {
			return nil, err
		}
		return &LikeExpr{E: l, Pat: pat, Neg: negated}, nil
	case p.eatWord("IN"):
		if err := p.expectPunct("("); err != nil {
			return nil, err
		}
		var list []Expr
		for {
			e, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			list = append(list, e)
			if p.cur().kind == tokOp && p.cur().text == "," {
				p.next()
				continue
			}
			break
		}
		if err := p.expectPunct(")"); err != nil {
			return nil, err
		}
		return &InExpr{E: l, List: list, Neg: negated}, nil
	case p.eatWord("IS"):
		neg := false
		if p.eatWord("NOT") {
			neg = true
		}
		if err := p.expectWord("NULL"); err != nil {
			return nil, err
		}
		return &IsNullExpr{E: l, Neg: neg}, nil
	default:
		if negated {
			return nil, perr("语法错误: 意外的 NOT (位置 %d)", t.pos)
		}
		return l, nil
	}
}

func (p *parser) peekWord(w string) bool {
	if p.pos+1 >= len(p.toks) {
		return false
	}
	t := p.toks[p.pos+1]
	return t.kind == tokIdent && isKeyword(t.text, w)
}

func isCmpOp(s string) bool {
	switch s {
	case "=", "!=", "<>", "<", ">", "<=", ">=":
		return true
	}
	return false
}

func normalizeCmp(op string) string {
	if op == "<>" || op == "!=" {
		return "!="
	}
	return op
}

func (p *parser) parseAdditive() (Expr, error) {
	l, err := p.parseMultiplicative()
	if err != nil {
		return nil, err
	}
	for p.cur().kind == tokOp && (p.cur().text == "+" || p.cur().text == "-") {
		op := p.next().text
		r, err := p.parseMultiplicative()
		if err != nil {
			return nil, err
		}
		l = &BinExpr{Op: op, L: l, R: r}
	}
	return l, nil
}

func (p *parser) parseMultiplicative() (Expr, error) {
	l, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for p.cur().kind == tokOp && (p.cur().text == "*" || p.cur().text == "/") {
		op := p.next().text
		r, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		l = &BinExpr{Op: op, L: l, R: r}
	}
	return l, nil
}

func (p *parser) parseUnary() (Expr, error) {
	if p.cur().kind == tokOp && (p.cur().text == "-" || p.cur().text == "+") {
		op := p.next().text
		e, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		if op == "-" {
			return &UnaryExpr{Op: "-", E: e}, nil
		}
		return e, nil
	}
	return p.parsePrimary()
}

func (p *parser) parsePrimary() (Expr, error) {
	t := p.cur()
	switch t.kind {
	case tokNumber:
		p.next()
		return &LitExpr{Val: normalizeLiteral(t.num)}, nil
	case tokString:
		p.next()
		return &LitExpr{Val: t.text}, nil
	case tokOp:
		if t.text == "(" {
			p.next()
			e, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			if err := p.expectPunct(")"); err != nil {
				return nil, err
			}
			return e, nil
		}
		if t.text == "*" {
			p.next()
			return &StarExpr{}, nil
		}
		return nil, perr("语法错误: 意外的运算符 %q (位置 %d)", t.text, t.pos)
	case tokIdent:
		u := upperASCII(t.text)
		switch u {
		case "TRUE":
			p.next()
			return &LitExpr{Val: true}, nil
		case "FALSE":
			p.next()
			return &LitExpr{Val: false}, nil
		case "NULL":
			p.next()
			return &LitExpr{Val: nil}, nil
		case "DEFAULT":
			p.next()
			return &DefaultExpr{}, nil
		}
		p.next()
		// qualified column a.b
		if p.cur().kind == tokOp && p.cur().text == "." && p.pos+1 < len(p.toks) && p.toks[p.pos+1].kind == tokIdent {
			p.next() // '.'
			col := p.next().text
			return &ColExpr{Name: t.text + "." + col}, nil
		}
		return &ColExpr{Name: t.text}, nil
	default:
		return nil, perr("语法错误: 意外的 EOF")
	}
}
