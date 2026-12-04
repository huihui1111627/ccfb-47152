package engine

// Statement and expression AST for the supported SQL subset.

type Stmt interface{ stmtNode() }

type Expr interface{ exprNode() }

type LitExpr struct {
	Val any
}

func (*LitExpr) exprNode() {}

// DefaultExpr is the DEFAULT keyword inside INSERT VALUES / SET.
type DefaultExpr struct{}

func (*DefaultExpr) exprNode() {}

type ColExpr struct {
	Name string
}

func (*ColExpr) exprNode() {}

type StarExpr struct {
	Table string // empty means *
}

func (*StarExpr) exprNode() {}

type BinExpr struct {
	Op string // = != <> < <= > >= + - * / AND OR LIKE
	L  Expr
	R  Expr
}

func (*BinExpr) exprNode() {}

type UnaryExpr struct {
	Op string // - + NOT
	E  Expr
}

func (*UnaryExpr) exprNode() {}

type InExpr struct {
	E    Expr
	List []Expr
	Neg  bool
}

func (*InExpr) exprNode() {}

type IsNullExpr struct {
	E   Expr
	Neg bool // true => IS NOT NULL
}

func (*IsNullExpr) exprNode() {}

type LikeExpr struct {
	E   Expr
	Pat Expr
	Neg bool
}

func (*LikeExpr) exprNode() {}

// ---------- DDL ----------

type ColDef struct {
	Name       string
	Type       ColType
	TypeText   string
	PK         bool
	NotNull    bool
	Unique     bool
	Default    any
	HasDefault bool
}

type CreateTableStmt struct {
	Name        string
	IfNotExists bool
	Cols        []*ColDef
}

func (*CreateTableStmt) stmtNode() {}

type CreateIndexStmt struct {
	Name        string
	Table       string
	Unique      bool
	IfNotExists bool
	Cols        []string
}

func (*CreateIndexStmt) stmtNode() {}

type DropTableStmt struct {
	Name     string
	IfExists bool
}

func (*DropTableStmt) stmtNode() {}

type DropIndexStmt struct {
	Name     string
	Table    string // optional; empty for DROP INDEX name (search all tables)
	IfExists bool
}

func (*DropIndexStmt) stmtNode() {}

type ShowTablesStmt struct{}

func (*ShowTablesStmt) stmtNode() {}

// ---------- DML ----------

type SetItem struct {
	Col string
	Val Expr
}

type InsertStmt struct {
	Table string
	Cols  []string // empty => all columns in order
	Rows  [][]Expr
}

func (*InsertStmt) stmtNode() {}

type UpdateStmt struct {
	Table     string
	Set       []SetItem
	Where     Expr
	CurrentOf string // non-empty => WHERE CURRENT OF cursor
}

func (*UpdateStmt) stmtNode() {}

type DeleteStmt struct {
	Table     string
	Where     Expr
	CurrentOf string
}

func (*DeleteStmt) stmtNode() {}

type OrderItem struct {
	Col  Expr
	Desc bool
}

type SelectStmt struct {
	Table     string
	Select    []Expr // StarExpr or expressions
	Distinct  bool
	Where     Expr
	Order     []OrderItem
	Limit     *int64
	Offset    int64
	ForUpdate bool
}

func (*SelectStmt) stmtNode() {}

// ---------- transaction control ----------

type BeginStmt struct{}

func (*BeginStmt) stmtNode() {}

type CommitStmt struct{}

func (*CommitStmt) stmtNode() {}

type RollbackStmt struct {
	ToSavepoint string // empty => rollback whole transaction
}

func (*RollbackStmt) stmtNode() {}

type SavepointStmt struct {
	Name string
}

func (*SavepointStmt) stmtNode() {}

type ReleaseStmt struct {
	Name string
}

func (*ReleaseStmt) stmtNode() {}

// ---------- cursors ----------

type CursorDir int

const (
	DirNext CursorDir = iota
	DirPrior
	DirFirst
	DirLast
	DirAbs
	DirRel
)

type DeclareStmt struct {
	Name   string
	Scroll bool
	Hold   bool
	Select *SelectStmt
}

func (*DeclareStmt) stmtNode() {}

type OpenStmt struct {
	Name string
}

func (*OpenStmt) stmtNode() {}

type FetchStmt struct {
	Name string
	Dir  CursorDir
	N    int64
}

func (*FetchStmt) stmtNode() {}

type MoveStmt struct {
	Name string
	Dir  CursorDir
	N    int64
}

func (*MoveStmt) stmtNode() {}

type CloseStmt struct {
	Name string
}

func (*CloseStmt) stmtNode() {}
