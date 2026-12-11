package sqlcore

import (
	"fmt"
	"strconv"
	"strings"
)

// Parse 把一条 SQL 语句解析成语法树。只支持这个子集，其余明确报错，
// 不做「静默忽略」——客户端应当立刻知道哪条不支持。
// FirstKeyword 返回语句的第一个关键字（小写）。HTTP 这类无状态通道需要先认出
// BEGIN/COMMIT/SAVEPOINT 这类控制语句，不该在上层再手写一套词法猜测。
func FirstKeyword(src string) string {
	toks, err := Lex(src)
	if err != nil || len(toks) == 0 {
		return ""
	}
	if toks[0].Kind != TokKeyword && toks[0].Kind != TokIdent {
		return ""
	}
	return strings.ToLower(toks[0].Text)
}

// IsTxKeyword 判断关键字是不是事务控制语句的开头（需要真实连接/会话才能用）。
func IsTxKeyword(kw string) bool {
	switch kw {
	case "begin", "start", "commit", "end", "rollback", "savepoint", "release", "abort":
		return true
	}
	return false
}

func Parse(src string) (Stmt, error) { return ParseDB(src, "") }

// ParseDB 在解析时就把「裸表名」补成当前库下的全名（db.table）。
// 放在解析期做而不是执行期：这样 AST 里存的一律是真实存储名，
// 执行器、catalog、权限、审计看到同一个名字，不会出现「界面上叫 orders、存储里叫 shop.orders」两套。
func ParseDB(src, db string) (Stmt, error) {
	toks, err := Lex(src)
	if err != nil {
		return nil, err
	}
	p := &Parser{toks: toks, db: db}
	st, err := p.parseStmt()
	if err != nil {
		return nil, err
	}
	// 允许尾部分号
	for p.peek().Kind == TokPunct && p.peek().Text == ";" {
		p.i++
	}
	if p.peek().Kind != TokEOF {
		return nil, p.errf("unexpected %q after statement", p.peek().Text)
	}
	return st, nil
}

// peekAt 往前看 n 个词法单元，用于判定括号后面是不是 SELECT。
func (p *Parser) peekAt(n int) Token {
	if p.i+n < len(p.toks) {
		return p.toks[p.i+n]
	}
	return Token{Kind: TokEOF}
}

// parseSubSelect 解析已经看到 "(" 的子查询：吞掉左括号，解析 SELECT（可含 UNION），吞掉右括号。
func (p *Parser) parseSubSelect() (Stmt, error) {
	if err := p.expectPunct("("); err != nil {
		return nil, err
	}
	st, err := p.parseSelect()
	if err != nil {
		return nil, err
	}
	if _, ok := st.(*SelectStmt); !ok {
		if _, ok := st.(*UnionStmt); !ok {
			return nil, p.errf("only SELECT is allowed in a subquery")
		}
	}
	if err := p.expectPunct(")"); err != nil {
		return nil, err
	}
	return st, nil
}

// parseWindowSpec 解析 OVER 后面的窗口定义：名字 / (PARTITION BY 列 [ORDER BY 列] [帧])。
func (p *Parser) parseWindowSpec() (*WindowSpec, error) {
	// OVER w：引用 WINDOW 子句里定义过的命名窗口
	if p.peek().Kind == TokIdent || p.peek().Kind == TokKeyword {
		if !(p.peek().Kind == TokPunct) {
			name, err := p.ident()
			if err != nil {
				return nil, err
			}
			return &WindowSpec{Name: name}, nil
		}
	}
	if err := p.expectPunct("("); err != nil {
		return nil, err
	}
	spec := &WindowSpec{}
	if p.acceptKw("partition") {
		if err := p.expectKw("by"); err != nil {
			return nil, err
		}
		for {
			c, err := p.qualified()
			if err != nil {
				return nil, err
			}
			spec.PartitionBy = append(spec.PartitionBy, c)
			if p.acceptPunct(",") {
				continue
			}
			break
		}
	}
	if p.acceptKw("order") {
		if err := p.expectKw("by"); err != nil {
			return nil, err
		}
		for {
			c, err := p.qualified()
			if err != nil {
				return nil, err
			}
			ok := OrderKey{Col: c}
			if p.acceptKw("desc") {
				ok.Desc = true
			} else {
				p.acceptKw("asc")
			}
			spec.OrderBy = append(spec.OrderBy, ok)
			if p.acceptPunct(",") {
				continue
			}
			break
		}
	}
	// 帧：ROWS BETWEEN ... AND ... / RANGE BETWEEN ... AND ...
	if p.isKw("rows") || p.isKw("range") {
		unit := strings.ToLower(p.peek().Text)
		p.i++
		fr, err := p.parseFrame(unit)
		if err != nil {
			return nil, err
		}
		spec.Frame = fr
	}
	if err := p.expectPunct(")"); err != nil {
		return nil, err
	}
	return spec, nil
}

// parseFrame 解析 BETWEEN start AND end（ROWS/RANGE 已消费）。
func (p *Parser) parseFrame(unit string) (*FrameSpec, error) {
	if err := p.expectKw("between"); err != nil {
		return nil, err
	}
	start, err := p.parseFrameBound()
	if err != nil {
		return nil, err
	}
	if err := p.expectKw("and"); err != nil {
		return nil, err
	}
	end, err := p.parseFrameBound()
	if err != nil {
		return nil, err
	}
	return &FrameSpec{Unit: unit, Start: start, End: end}, nil
}

// parseFrameBound 解析帧端点。
func (p *Parser) parseFrameBound() (FrameBound, error) {
	switch {
	case p.acceptKw("unbounded"):
		if p.acceptKw("preceding") {
			return FrameBound{Kind: "unbounded_preceding"}, nil
		}
		if p.acceptKw("following") {
			return FrameBound{Kind: "unbounded_following"}, nil
		}
		return FrameBound{}, p.errf("expected PRECEDING or FOLLOWING after UNBOUNDED")
	case p.isKw("current"):
		p.i++
		if err := p.expectKw("row"); err != nil {
			return FrameBound{}, err
		}
		return FrameBound{Kind: "current"}, nil
	}
	// ROWS 帧要整数偏移，RANGE 帧允许小数（值域）。
	n, err := p.numLit()
	if err != nil {
		return FrameBound{}, p.errf("expected frame bound offset")
	}
	if p.acceptKw("preceding") {
		return FrameBound{Kind: "preceding", N: n}, nil
	}
	if p.acceptKw("following") {
		return FrameBound{Kind: "following", N: n}, nil
	}
	return FrameBound{}, p.errf("expected PRECEDING or FOLLOWING")
}

// ParseExpr 解析一个独立表达式。CHECK 约束以文本形式落盘，写入时靠它还原。
func ParseExpr(src string) (Expr, error) {
	toks, err := Lex(src)
	if err != nil {
		return nil, err
	}
	p := &Parser{toks: toks}
	e, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	if p.peek().Kind != TokEOF {
		return nil, p.errf("unexpected %q in expression", p.peek().Text)
	}
	return e, nil
}

// Parser 是递归下降解析器。
type Parser struct {
	toks   []Token
	i      int
	nparam int // ? 占位符按出现顺序编号
	// db 是会话当前库：裸表名解析成 db.table。空串或 DefaultDB 表示默认库，表名不加前缀
	// （0.26.0 之前的库都属于默认库，所以老数据一个字节都不用搬）。
	db string
	// ctes 是当前语句已声明的 CTE 名：FROM 里命中它们的名字是查询内别名，不能加库前缀。
	ctes map[string]bool
}

func (p *Parser) peek() Token { return p.toks[p.i] }

// rest 返回从当前位置到结尾的原文（关键字大小写保持原样），用于 SET 这类不解析的语句。
func (p *Parser) rest() string {
	var b strings.Builder
	for _, t := range p.toks[p.i:] {
		if t.Kind == TokEOF {
			break
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(t.Text)
	}
	p.i = len(p.toks) - 1
	return b.String()
}

func (p *Parser) peekN(n int) Token {
	if p.i+n >= len(p.toks) {
		return p.toks[len(p.toks)-1]
	}
	return p.toks[p.i+n]
}

func (p *Parser) next() Token {
	t := p.toks[p.i]
	if p.i < len(p.toks)-1 {
		p.i++
	}
	return t
}

func (p *Parser) errf(format string, args ...any) error {
	pos := p.peek().Pos
	return fmt.Errorf("sql: "+format+" (at %d)", append(args, pos)...)
}

// isKw 判断当前词是否是关键字 kw（大小写不敏感）。
func (p *Parser) isKw(kw string) bool {
	t := p.peek()
	return t.Kind == TokKeyword && strings.EqualFold(t.Text, kw) || t.Kind == TokIdent && strings.EqualFold(t.Text, kw)
}

func (p *Parser) acceptKw(kw string) bool {
	if p.isKw(kw) {
		p.i++
		return true
	}
	return false
}

func (p *Parser) expectKw(kw string) error {
	if !p.acceptKw(kw) {
		return p.errf("expected %s", strings.ToUpper(kw))
	}
	return nil
}

func (p *Parser) acceptPunct(s string) bool {
	t := p.peek()
	if t.Kind == TokPunct && t.Text == s {
		p.i++
		return true
	}
	return false
}

func (p *Parser) expectPunct(s string) error {
	if !p.acceptPunct(s) {
		return p.errf("expected %q", s)
	}
	return nil
}

func (p *Parser) ident() (string, error) {
	t := p.peek()
	if t.Kind != TokIdent && t.Kind != TokKeyword {
		return "", p.errf("expected identifier")
	}
	p.i++
	return t.Text, nil
}

// tableRef 读一个表引用，允许 db.table 限定；裸表名落到会话当前库。
// 全名直接用 "." 拼接：库与表名本身都不允许 "."（validName 只放行字母数字 _-.，
// 但建表时会把 "." 当非法字符挡掉），所以拆回来不会有歧义。
func (p *Parser) tableRef() (string, error) {
	name, err := p.ident()
	if err != nil {
		return "", err
	}
	if p.peek().Kind == TokPunct && p.peek().Text == "." {
		p.i++
		tbl, err := p.ident()
		if err != nil {
			return "", err
		}
		// 显式写 main.t 要落回默认库的裸名字：默认库的表在存储里就叫 t。
		if name == DefaultDB {
			return tbl, nil
		}
		return name + "." + tbl, nil
	}
	if p.ctes[name] {
		return name, nil
	}
	return QualifyTable(p.db, name), nil
}

func (p *Parser) parseStmt() (Stmt, error) {
	t := p.peek()
	if t.Kind != TokKeyword && t.Kind != TokIdent {
		return nil, p.errf("expected statement")
	}
	switch strings.ToLower(t.Text) {
	case "select":
		return p.parseSelect()
	case "with":
		return p.parseWith()
	case "alter":
		return p.parseAlter()
	case "savepoint":
		p.i++
		name, err := p.ident()
		if err != nil {
			return nil, err
		}
		return &SavepointStmt{Kind: "save", Name: name}, nil
	case "release":
		p.i++
		p.acceptKw("savepoint")
		name, err := p.ident()
		if err != nil {
			return nil, err
		}
		return &SavepointStmt{Kind: "release", Name: name}, nil
	case "insert":
		return p.parseInsert()
	case "update":
		return p.parseUpdate()
	case "delete":
		return p.parseDelete()
	case "grant":
		return p.parseGrant(false)
	case "revoke":
		return p.parseGrant(true)
	case "create":
		return p.parseCreate()
	case "drop":
		return p.parseDrop()
	case "begin":
		p.i++
		p.acceptKw("transaction")
		iso, err := p.parseIsolationClause()
		if err != nil {
			return nil, err
		}
		return &BeginStmt{Isolation: iso}, nil
	case "start":
		p.i++
		if err := p.expectKw("transaction"); err != nil {
			return nil, err
		}
		iso, err := p.parseIsolationClause()
		if err != nil {
			return nil, err
		}
		return &BeginStmt{Isolation: iso}, nil
	case "commit":
		p.i++
		p.acceptKw("transaction")
		return &CommitStmt{}, nil
	case "end":
		p.i++
		return &CommitStmt{}, nil
	case "rollback":
		p.i++
		p.acceptKw("transaction")
		p.acceptKw("work")
		if p.acceptKw("to") {
			p.acceptKw("savepoint")
			name, err := p.ident()
			if err != nil {
				return nil, err
			}
			return &SavepointStmt{Kind: "rollback", Name: name}, nil
		}
		return &RollbackStmt{}, nil
	case "set":
		// SET TRANSACTION ISOLATION LEVEL ... 单独识别：它改变读视图，不能当无操作。
		if iso, ok, err := p.trySetTransactionIsolation(); ok || err != nil {
			return iso, err
		}
		// 其余 SET 的语法太杂（SET x = y / SET x TO y / SET TIME ZONE ...），
		// 不求值也不校验，整条当无操作处理，原文留作日志。
		return &SetStmt{Text: p.rest()}, nil
	case "reset":
		return &SetStmt{Text: p.rest()}, nil
	case "show":
		p.i++
		name, err := p.ident()
		if err != nil {
			return nil, err
		}
		switch strings.ToLower(name) {
		case "columns":
			// SHOW COLUMNS FROM t 等价于 DESCRIBE t：客户端习惯不一样，两种都认
			p.acceptKw("from")
			tbl, err := p.tableRef()
			if err != nil {
				return nil, err
			}
			return &DescribeStmt{Table: tbl}, nil
		case "grants":
			st := &ShowGrantsStmt{}
			if p.acceptKw("for") {
				r, err := p.ident()
				if err != nil {
					return nil, err
				}
				st.Role = r
			}
			return st, nil
		case "databases", "schemas":
			return &ShowDBsStmt{}, nil
		case "tables":
			st := &ShowTablesStmt{}
			if p.acceptKw("from") || p.acceptKw("in") {
				db, err := p.ident()
				if err != nil {
					return nil, err
				}
				st.DB = db
			}
			return st, nil
		}
		return &ShowStmt{Name: name}, nil
	case "use":
		p.i++
		db, err := p.ident()
		if err != nil {
			return nil, err
		}
		return &UseDBStmt{Name: db}, nil
	case "describe", "desc":
		p.i++
		tbl, err := p.tableRef()
		if err != nil {
			return nil, err
		}
		return &DescribeStmt{Table: tbl}, nil
	case "analyze":
		p.i++
		st := &AnalyzeStmt{}
		if p.peek().Kind == TokIdent || p.peek().Kind == TokKeyword {
			if !isClauseKw(p.peek().Text) {
				tbl, err := p.tableRef()
				if err != nil {
					return nil, err
				}
				st.Table = tbl
			}
		}
		return st, nil
	case "explain":
		p.i++
		inner, err := p.parseStmt()
		if err != nil {
			return nil, err
		}
		return &ExplainStmt{Inner: inner}, nil
	case "discard", "deallocate", "listen", "unlisten", "load", "vacuum":
		return &NoopStmt{Tag: strings.ToUpper(t.Text)}, nil
	}
	return nil, p.errf("unsupported statement %q", t.Text)
}

func (p *Parser) parseCreate() (Stmt, error) {
	// CREATE FULLTEXT INDEX [name] ON t (col)
	if strings.EqualFold(p.peekAt(1).Text, "fulltext") {
		p.i += 2
		if err := p.expectKw("index"); err != nil {
			return nil, err
		}
		if !p.acceptKw("on") {
			// 允许写索引名：CREATE FULLTEXT INDEX idx ON t(c)
			if _, err := p.ident(); err != nil {
				return nil, err
			}
			if err := p.expectKw("on"); err != nil {
				return nil, err
			}
		}
		tbl, err := p.tableRef()
		if err != nil {
			return nil, err
		}
		if err := p.expectPunct("("); err != nil {
			return nil, err
		}
		col, err := p.ident()
		if err != nil {
			return nil, err
		}
		if err := p.expectPunct(")"); err != nil {
			return nil, err
		}
		return &CreateFulltextStmt{Table: tbl, Col: col}, nil
	}
	// CREATE ROLE 与建表/建索引/建库是同一层的关键字，但语义完全不同，先分流。
	if p.peekAt(1).Kind == TokKeyword || p.peekAt(1).Kind == TokIdent {
		if strings.EqualFold(p.peekAt(1).Text, "role") {
			p.i += 2
			st := &CreateRoleStmt{}
			if p.acceptKw("if") {
				if err := p.expectKw("not"); err != nil {
					return nil, err
				}
				if err := p.expectKw("exists"); err != nil {
					return nil, err
				}
				st.IfNotExists = true
			}
			name, err := p.ident()
			if err != nil {
				return nil, err
			}
			st.Name = name
			return st, nil
		}
	}
	p.next() // create
	if p.acceptKw("database") || p.acceptKw("schema") {
		st := &CreateDBStmt{}
		if p.acceptKw("if") {
			if err := p.expectKw("not"); err != nil {
				return nil, err
			}
			if err := p.expectKw("exists"); err != nil {
				return nil, err
			}
			st.IfNotEx = true
		}
		name, err := p.ident()
		if err != nil {
			return nil, err
		}
		st.Name = name
		return st, nil
	}
	if p.acceptKw("index") {
		return p.parseCreateIndex()
	}
	if p.acceptKw("unique") {
		if err := p.expectKw("index"); err != nil {
			return nil, err
		}
		st, err := p.parseCreateIndex()
		if err != nil {
			return nil, err
		}
		if ci, ok := st.(*CreateIndexStmt); ok {
			ci.Unique = true
		}
		return st, nil
	}
	if err := p.expectKw("table"); err != nil {
		return nil, fmt.Errorf("%w", err)
	}
	// CREATE TABLE IF NOT EXISTS：Node 后端启动时准备表结构必备（MySQL/PG 都有）
	ifNotExists := false
	if p.acceptKw("if") {
		if err := p.expectKw("not"); err != nil {
			return nil, err
		}
		if err := p.expectKw("exists"); err != nil {
			return nil, err
		}
		ifNotExists = true
	}
	name, err := p.tableRef()
	if err != nil {
		return nil, err
	}
	if err := p.expectPunct("("); err != nil {
		return nil, err
	}
	st := &CreateTableStmt{Name: name, IfNotExists: ifNotExists}
	for {
		// 表级约束：FOREIGN KEY (a, b) REFERENCES t(x, y) [ON DELETE ...]
		// 也接受 CONSTRAINT name FOREIGN KEY ...
		if p.isKw("constraint") || p.isKw("foreign") {
			if p.acceptKw("constraint") {
				if _, err := p.ident(); err != nil {
					return nil, err
				}
			}
			if err := p.expectKw("foreign"); err != nil {
				return nil, err
			}
			if err := p.expectKw("key"); err != nil {
				return nil, err
			}
			if err := p.expectPunct("("); err != nil {
				return nil, err
			}
			var cols []string
			for {
				c, err := p.ident()
				if err != nil {
					return nil, err
				}
				cols = append(cols, c)
				if p.acceptPunct(",") {
					continue
				}
				break
			}
			if err := p.expectPunct(")"); err != nil {
				return nil, err
			}
			if err := p.expectKw("references"); err != nil {
				return nil, err
			}
			// 父表同样要落当前库：否则非默认库里建的外键会去默认库找同名表，
			// 找到就静默连错、找不到就报 unknown table（见 0.26.1 修复）。
			parent, err := p.tableRef()
			if err != nil {
				return nil, err
			}
			if err := p.expectPunct("("); err != nil {
				return nil, err
			}
			var refCols []string
			for {
				c, err := p.ident()
				if err != nil {
					return nil, err
				}
				refCols = append(refCols, c)
				if p.acceptPunct(",") {
					continue
				}
				break
			}
			if err := p.expectPunct(")"); err != nil {
				return nil, err
			}
			fk := FKDef{Name: table_fk_name(name, cols), Cols: cols, RefTable: parent, RefCols: refCols}
			if err := p.parseFKAction(&fk); err != nil {
				return nil, err
			}
			st.FKs = append(st.FKs, fk)
			if p.acceptPunct(",") {
				continue
			}
			break
		}
		col, err := p.ident()
		if err != nil {
			return nil, err
		}
		typ, err := p.parseType()
		if err != nil {
			return nil, err
		}
		def := ColDef{Name: col, Type: typ}
		// 列约束按任意顺序出现（PRIMARY KEY / UNIQUE / NOT NULL / NULL / CHECK / DEFAULT / REFERENCES），
		// 逐个吃直到不是约束关键字为止。
		for {
			switch {
			case p.acceptKw("primary"):
				if err := p.expectKw("key"); err != nil {
					return nil, err
				}
				if st.Primary != "" {
					return nil, p.errf("multiple primary keys are not supported")
				}
				st.Primary = col
				def.NotNull = true
				continue
			case p.acceptKw("unique"):
				def.Unique = true
				continue
			case p.acceptKw("not"):
				if err := p.expectKw("null"); err != nil {
					return nil, err
				}
				def.NotNull = true
				continue
			case p.acceptKw("null"):
				def.NotNull = false
				continue
			case p.acceptKw("check"):
				if err := p.expectPunct("("); err != nil {
					return nil, err
				}
				ck, err := p.parseExpr()
				if err != nil {
					return nil, err
				}
				if err := p.expectPunct(")"); err != nil {
					return nil, err
				}
				def.Check = exprString(ck)
				continue
			case p.acceptKw("default"):
				de, err := p.parseExpr()
				if err != nil {
					return nil, err
				}
				def.Default = exprString(de)
				continue
			case p.acceptKw("references"):
				parent, err := p.tableRef()
				if err != nil {
					return nil, err
				}
				refCol := ""
				if p.acceptPunct("(") {
					if refCol, err = p.ident(); err != nil {
						return nil, err
					}
					if err := p.expectPunct(")"); err != nil {
						return nil, err
					}
				}
				def.Ref = parent
				if refCol != "" {
					def.Ref = parent + "." + refCol
				}
				fk := FKDef{Name: fkName(name, def), Cols: []string{def.Name}, RefTable: parent, RefCols: []string{refCol}}
				if fk.RefCols[0] == "" {
					fk.RefCols[0] = "id"
				}
				if err := p.parseFKAction(&fk); err != nil {
					return nil, err
				}
				def.OnDelete = fk.OnDelete
				def.Deferred = fk.Deferred
				continue
			case p.acceptKw("collate"):
				return nil, p.errf("COLLATE is not supported")
			case p.acceptKw("auto_increment"):
				return nil, p.errf("AUTO_INCREMENT is not supported")
			}
			break
		}
		st.Cols = append(st.Cols, def)
		if p.acceptPunct(",") {
			continue
		}
		break
	}
	if err := p.expectPunct(")"); err != nil {
		return nil, err
	}
	if st.Primary == "" {
		st.Primary = "id"
	}
	return st, nil
}

// parseFKAction 解析 ON DELETE / ON UPDATE 动作。ON UPDATE 一律按 CASCADE 语义处理
// （与 ON DELETE 共用一套传播逻辑），其余动作按名字映射。
func (p *Parser) parseFKAction(fk *FKDef) error {
	for p.isKw("on") || p.isKw("deferrable") || p.isKw("not") || p.isKw("initially") {
		// DEFERRABLE / NOT DEFERRABLE / INITIALLY DEFERRED|IMMEDIATE：
		// 只有 DEFERRABLE INITIALLY DEFERRED 才真正延迟到 COMMIT 检查，
		// 其余写法按立即检查处理（语义等价，不必假装支持 SET CONSTRAINTS）。
		if p.acceptKw("deferrable") {
			fk.Deferred = true
			continue
		}
		if p.acceptKw("not") {
			if err := p.expectKw("deferrable"); err != nil {
				return err
			}
			fk.Deferred = false
			continue
		}
		if p.acceptKw("initially") {
			switch {
			case p.acceptKw("deferred"):
				fk.Deferred = true
			case p.acceptKw("immediate"):
			default:
				return p.errf("expected DEFERRED or IMMEDIATE after INITIALLY")
			}
			continue
		}
		p.i++
		isDelete := p.acceptKw("delete")
		if !isDelete {
			if err := p.expectKw("update"); err != nil {
				return err
			}
		}
		var action string
		switch {
		case p.acceptKw("cascade"):
			action = "cascade"
		case p.acceptKw("restrict"):
			action = "restrict"
		case p.acceptKw("set"):
			if p.acceptKw("null") {
				action = "set_null"
			} else if p.acceptKw("default") {
				action = "set_default"
			} else {
				return p.errf("expected NULL or DEFAULT after SET")
			}
		case p.acceptKw("no"):
			if err := p.expectKw("action"); err != nil {
				return err
			}
			action = "restrict"
		default:
			return p.errf("unsupported foreign key action")
		}
		if isDelete {
			fk.OnDelete = action
		}
	}
	return nil
}

// table_fk_name 生成表级外键的默认名字（与 PG 的命名习惯一致：表_列1_列2_fkey）。
func table_fk_name(table string, cols []string) string {
	return table + "_" + strings.Join(cols, "_") + "_fkey"
}

func (p *Parser) parseType() (string, error) {
	t := p.peek()
	if t.Kind != TokKeyword && t.Kind != TokIdent {
		return "", p.errf("expected column type")
	}
	p.i++
	name := strings.ToLower(t.Text)
	// 带精度的类型：varchar(255) / numeric(10,2)
	if p.peek().Kind == TokPunct && p.peek().Text == "(" {
		p.i++
		for p.peek().Kind != TokPunct || p.peek().Text != ")" {
			if p.peek().Kind == TokEOF {
				return "", p.errf("unterminated type")
			}
			p.i++
		}
		p.i++
	}
	switch name {
	case "int", "integer", "int2", "int4", "bigint", "int8", "smallint", "serial", "bigserial":
		return "int", nil
	case "float", "double", "real", "float4", "float8":
		return "float", nil
	case "numeric", "decimal", "money":
		// 定点小数：内部按 1e6 标度整数存放，加减乘除精确到 6 位
		return "decimal", nil
	case "date":
		return "date", nil
	case "timestamp", "timestamptz", "datetime":
		return "timestamp", nil
	case "bool", "boolean":
		return "bool", nil
	case "json", "jsonb":
		return "json", nil
	case "text", "varchar", "char", "character", "string", "uuid", "time", "bytea":
		return "text", nil
	}
	return "", p.errf("unsupported column type %q", name)
}

func (p *Parser) parseCreateIndex() (Stmt, error) {
	ifNotExists := false
	if p.acceptKw("if") {
		if err := p.expectKw("not"); err != nil {
			return nil, err
		}
		if err := p.expectKw("exists"); err != nil {
			return nil, err
		}
		ifNotExists = true
	}
	name, err := p.ident()
	if err != nil {
		return nil, err
	}
	if p.acceptKw("on") {
		return p.parseCreateIndexBody(name, ifNotExists)
	}
	// 兼容 CREATE INDEX ON t (c) 省略索引名
	return p.parseCreateIndexBody("", ifNotExists)
}

func (p *Parser) parseCreateIndexBody(name string, ifNotExists bool) (Stmt, error) {
	table, err := p.tableRef()
	if err != nil {
		return nil, err
	}
	if err := p.expectPunct("("); err != nil {
		return nil, err
	}
	st := &CreateIndexStmt{Name: name, Table: table, IfNotExists: ifNotExists}
	for {
		col, err := p.ident()
		if err != nil {
			return nil, err
		}
		st.Cols = append(st.Cols, col)
		if p.acceptPunct(",") {
			continue
		}
		break
	}
	if err := p.expectPunct(")"); err != nil {
		return nil, err
	}
	if st.Name == "" {
		st.Name = table + "_" + strings.Join(st.Cols, "_")
	}
	return st, nil
}

func (p *Parser) parseDrop() (Stmt, error) {
	if strings.EqualFold(p.peekAt(1).Text, "fulltext") {
		p.i += 2
		if err := p.expectKw("index"); err != nil {
			return nil, err
		}
		if !p.acceptKw("on") {
			if _, err := p.ident(); err != nil {
				return nil, err
			}
			if err := p.expectKw("on"); err != nil {
				return nil, err
			}
		}
		tbl, err := p.tableRef()
		if err != nil {
			return nil, err
		}
		if err := p.expectPunct("("); err != nil {
			return nil, err
		}
		col, err := p.ident()
		if err != nil {
			return nil, err
		}
		if err := p.expectPunct(")"); err != nil {
			return nil, err
		}
		return &CreateFulltextStmt{Table: tbl, Col: col, Drop: true}, nil
	}
	if (p.peekAt(1).Kind == TokKeyword || p.peekAt(1).Kind == TokIdent) && strings.EqualFold(p.peekAt(1).Text, "role") {
		p.i += 2
		st := &DropRoleStmt{}
		if p.acceptKw("if") {
			if err := p.expectKw("exists"); err != nil {
				return nil, err
			}
			st.IfExists = true
		}
		name, err := p.ident()
		if err != nil {
			return nil, err
		}
		st.Name = name
		return st, nil
	}
	p.next() // drop
	if p.acceptKw("database") || p.acceptKw("schema") {
		st := &DropDBStmt{}
		if p.acceptKw("if") {
			if err := p.expectKw("exists"); err != nil {
				return nil, err
			}
			st.IfExists = true
		}
		name, err := p.ident()
		if err != nil {
			return nil, err
		}
		st.Name = name
		return st, nil
	}
	if p.acceptKw("index") {
		// DROP INDEX 只是删清单，引擎侧的排序键由下一次重建覆盖
		if _, err := p.ident(); err != nil {
			return nil, err
		}
		return &DropTableStmt{}, nil
	}
	if err := p.expectKw("table"); err != nil {
		return nil, err
	}
	st := &DropTableStmt{}
	if p.acceptKw("if") {
		if err := p.expectKw("exists"); err != nil {
			return nil, err
		}
		st.IfExists = true
	}
	name, err := p.tableRef()
	if err != nil {
		return nil, err
	}
	st.Name = name
	return st, nil
}

func (p *Parser) parseInsert() (Stmt, error) {
	p.next() // insert
	if err := p.expectKw("into"); err != nil {
		return nil, err
	}
	table, err := p.tableRef()
	if err != nil {
		return nil, err
	}
	st := &InsertStmt{Table: table}
	if p.acceptPunct("(") {
		for {
			col, err := p.ident()
			if err != nil {
				return nil, err
			}
			st.Cols = append(st.Cols, col)
			if p.acceptPunct(",") {
				continue
			}
			break
		}
		if err := p.expectPunct(")"); err != nil {
			return nil, err
		}
	}
	// INSERT INTO t (cols) SELECT ...：源可以是 SELECT / UNION / 带 WITH 的查询
	switch kw := strings.ToLower(p.peek().Text); kw {
	case "select", "with":
		sel, err := p.parseSelect()
		if err != nil {
			return nil, err
		}
		st.Sel = sel
		if err := p.parseOnConflict(st); err != nil {
			return nil, err
		}
		return st, nil
	case "values":
	default:
		return nil, p.errf("expected VALUES or SELECT after INSERT INTO %s", table)
	}
	if err := p.expectKw("values"); err != nil {
		return nil, err
	}
	for {
		if err := p.expectPunct("("); err != nil {
			return nil, err
		}
		var row []Expr
		for {
			e, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			row = append(row, e)
			if p.acceptPunct(",") {
				continue
			}
			break
		}
		if err := p.expectPunct(")"); err != nil {
			return nil, err
		}
		st.Rows = append(st.Rows, row)
		if p.acceptPunct(",") {
			continue
		}
		break
	}
	if err := p.parseOnConflict(st); err != nil {
		return nil, err
	}
	return st, nil
}

// parseOnConflict 解析 UPSERT 子句：
//
//	ON CONFLICT [(col, ...)] DO NOTHING
//	ON CONFLICT [(col, ...)] DO UPDATE SET c = expr [, ...] [WHERE ...]
//
// 没有这个子句时主键冲突照旧报错；有了它，冲突行按 DO 的动作处理（同一语句内原子）。
func (p *Parser) parseOnConflict(st *InsertStmt) error {
	if !p.acceptKw("on") {
		return nil
	}
	if err := p.expectKw("conflict"); err != nil {
		return err
	}
	cc := &ConflictClause{}
	if p.acceptPunct("(") {
		for {
			col, err := p.ident()
			if err != nil {
				return err
			}
			cc.Cols = append(cc.Cols, col)
			if p.acceptPunct(",") {
				continue
			}
			break
		}
		if err := p.expectPunct(")"); err != nil {
			return err
		}
	}
	if err := p.expectKw("do"); err != nil {
		return err
	}
	switch {
	case p.acceptKw("nothing"):
		cc.Do = "nothing"
	case p.isKw("update"):
		p.i++
		if err := p.expectKw("set"); err != nil {
			return err
		}
		for {
			col, err := p.ident()
			if err != nil {
				return err
			}
			if p.peek().Kind != TokOp || p.peek().Text != "=" {
				return p.errf("expected = in SET")
			}
			p.i++
			e, err := p.parseExpr()
			if err != nil {
				return err
			}
			cc.Sets = append(cc.Sets, Assign{Col: col, Expr: e})
			if p.acceptPunct(",") {
				continue
			}
			break
		}
		cc.Do = "update"
		if p.acceptKw("where") {
			w, err := p.parseExpr()
			if err != nil {
				return err
			}
			cc.Where = w
		}
	default:
		return p.errf("expected NOTHING or UPDATE after DO")
	}
	st.OnConflict = cc
	return nil
}

func (p *Parser) parseUpdate() (Stmt, error) {
	p.next() // update
	table, err := p.tableRef()
	if err != nil {
		return nil, err
	}
	if err := p.expectKw("set"); err != nil {
		return nil, err
	}
	st := &UpdateStmt{Table: table}
	for {
		col, err := p.ident()
		if err != nil {
			return nil, err
		}
		if p.peek().Kind != TokOp || p.peek().Text != "=" {
			return nil, p.errf("expected = in SET")
		}
		p.i++
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		st.Sets = append(st.Sets, Assign{Col: col, Expr: e})
		if p.acceptPunct(",") {
			continue
		}
		break
	}
	if p.acceptKw("where") {
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		st.Where = e
	}
	return st, nil
}

func (p *Parser) parseDelete() (Stmt, error) {
	p.next() // delete
	if err := p.expectKw("from"); err != nil {
		return nil, err
	}
	table, err := p.tableRef()
	if err != nil {
		return nil, err
	}
	st := &DeleteStmt{Table: table}
	if p.acceptKw("where") {
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		st.Where = e
	}
	return st, nil
}

// parseSelect 解析一条 SELECT，包含 UNION [ALL] 链（SQL 标准：末尾 ORDER BY/LIMIT 作用于整个并集）。
func (p *Parser) parseSelect() (Stmt, error) {
	// WITH 也可以出现在括号里：FROM (WITH ... SELECT ...) t / IN (WITH ... SELECT ...)
	if p.isKw("with") {
		return p.parseWith()
	}
	first, err := p.parseSelectCore()
	if err != nil {
		return nil, err
	}
	if !p.isKw("union") {
		return first, nil
	}
	u := &UnionStmt{Parts: []Stmt{first}}
	// 第一段自己的 ORDER BY/LIMIT 属于并集
	u.OrderBy, u.Limit, u.Offset = first.OrderBy, first.Limit, first.Offset
	first.OrderBy, first.Limit, first.Offset = nil, -1, 0

	for p.acceptKw("union") {
		all := p.acceptKw("all")
		if !all {
			p.acceptKw("distinct")
		}
		var part Stmt
		if p.peek().Kind == TokPunct && p.peek().Text == "(" && p.peekAt(1).Kind == TokKeyword && strings.EqualFold(p.peekAt(1).Text, "select") {
			part, err = p.parseSubSelect()
		} else {
			part, err = p.parseSelectCore()
		}
		if err != nil {
			return nil, err
		}
		if sub, ok := part.(*SelectStmt); ok && (len(sub.OrderBy) > 0 || sub.Limit >= 0 || sub.Offset > 0) {
			// 未加括号的尾部 ORDER BY/LIMIT 属于整个并集
			u.OrderBy, u.Limit, u.Offset = sub.OrderBy, sub.Limit, sub.Offset
			sub.OrderBy, sub.Limit, sub.Offset = nil, -1, 0
		}
		u.Parts = append(u.Parts, part)
		u.All = append(u.All, all)
	}
	if len(u.Parts) == 1 {
		return u.Parts[0], nil
	}
	return u, nil
}

// parseWith 解析 WITH [RECURSIVE] name [(cols)] AS (SELECT ...) [, ...] 主体。
// 只支持非递归 CTE：写了 RECURSIVE 会在执行阶段明确报错，不静默当成普通 CTE。
func (p *Parser) parseWith() (Stmt, error) {
	p.next() // with
	st := &WithStmt{}
	st.Recursive = p.acceptKw("recursive")
	// CTE 名是查询内别名，FROM 里出现时不能加库前缀，所以边解析边登记。
	if p.ctes == nil {
		p.ctes = map[string]bool{}
	}
	for {
		name, err := p.ident()
		if err != nil {
			return nil, err
		}
		p.ctes[name] = true
		cte := CTE{Name: name}
		if p.acceptPunct("(") {
			for {
				col, err := p.ident()
				if err != nil {
					return nil, err
				}
				cte.Cols = append(cte.Cols, col)
				if p.acceptPunct(",") {
					continue
				}
				break
			}
			if err := p.expectPunct(")"); err != nil {
				return nil, err
			}
		}
		if err := p.expectKw("as"); err != nil {
			return nil, err
		}
		if err := p.expectPunct("("); err != nil {
			return nil, err
		}
		body, err := p.parseSelect()
		if err != nil {
			return nil, err
		}
		if err := p.expectPunct(")"); err != nil {
			return nil, err
		}
		cte.Sel = body
		st.CTEs = append(st.CTEs, cte)
		if p.acceptPunct(",") {
			continue
		}
		break
	}
	// 主体可以是 SELECT，也可以是 INSERT/UPDATE/DELETE（PG 允许，CTE 在它们的
	// 子查询里可见）；DDL 不在此列，写 CREATE 会走到下面的报错分支。
	switch kw := strings.ToLower(p.peek().Text); kw {
	case "select", "with":
		body, err := p.parseSelect()
		if err != nil {
			return nil, err
		}
		st.Body = body
	case "insert":
		body, err := p.parseInsert()
		if err != nil {
			return nil, err
		}
		st.Body = body
	case "update":
		body, err := p.parseUpdate()
		if err != nil {
			return nil, err
		}
		st.Body = body
	case "delete":
		body, err := p.parseDelete()
		if err != nil {
			return nil, err
		}
		st.Body = body
	default:
		return nil, p.errf("WITH must be followed by SELECT / INSERT / UPDATE / DELETE")
	}
	return st, nil
}

// parseAlter 解析 ALTER TABLE：ADD COLUMN / DROP COLUMN / RENAME COLUMN / RENAME TO。
func (p *Parser) parseAlter() (Stmt, error) {
	p.next() // alter
	if err := p.expectKw("table"); err != nil {
		return nil, err
	}
	tbl, err := p.tableRef()
	if err != nil {
		return nil, err
	}
	st := &AlterStmt{Table: tbl}
	switch {
	case p.acceptKw("add"):
		p.acceptKw("column")
		col, err := p.ident()
		if err != nil {
			return nil, err
		}
		typ, err := p.parseType()
		if err != nil {
			return nil, err
		}
		def := ColDef{Name: col, Type: typ}
		// 与 CREATE TABLE 一样支持任意顺序的列约束；主键不允许事后加（会改记录键）
		for {
			switch {
			case p.acceptKw("not"):
				if err := p.expectKw("null"); err != nil {
					return nil, err
				}
				def.NotNull = true
				continue
			case p.acceptKw("null"):
				def.NotNull = false
				continue
			case p.acceptKw("unique"):
				def.Unique = true
				continue
			case p.acceptKw("check"):
				if err := p.expectPunct("("); err != nil {
					return nil, err
				}
				ck, err := p.parseExpr()
				if err != nil {
					return nil, err
				}
				if err := p.expectPunct(")"); err != nil {
					return nil, err
				}
				def.Check = exprString(ck)
				continue
			case p.acceptKw("default"):
				de, err := p.parseExpr()
				if err != nil {
					return nil, err
				}
				def.Default = exprString(de)
				continue
			case p.acceptKw("primary"):
				return nil, p.errf("ALTER TABLE cannot add a primary key column; use CREATE TABLE")
			case p.acceptKw("references"):
				return nil, p.errf("ALTER TABLE cannot add a column with REFERENCES; add the column, then recreate the table with the constraint")
			}
			break
		}
		st.Action = "add_column"
		st.Col = def
		return st, nil
	case p.acceptKw("drop"):
		p.acceptKw("column")
		if p.acceptKw("if") {
			if err := p.expectKw("exists"); err != nil {
				return nil, err
			}
			st.IfExists = true
		}
		name, err := p.ident()
		if err != nil {
			return nil, err
		}
		st.Action = "drop_column"
		st.OldName = name
		return st, nil
	case p.acceptKw("rename"):
		if p.acceptKw("to") {
			name, err := p.ident()
			if err != nil {
				return nil, err
			}
			st.Action = "rename_table"
			st.NewName = name
			return st, nil
		}
		p.acceptKw("column")
		old, err := p.ident()
		if err != nil {
			return nil, err
		}
		if err := p.expectKw("to"); err != nil {
			return nil, err
		}
		nw, err := p.ident()
		if err != nil {
			return nil, err
		}
		st.Action = "rename_column"
		st.OldName, st.NewName = old, nw
		return st, nil
	}
	return nil, p.errf("unsupported ALTER TABLE action (supported: ADD COLUMN / DROP COLUMN / RENAME COLUMN / RENAME TO)")
}

func (p *Parser) parseSelectCore() (*SelectStmt, error) {
	p.next() // select
	st := &SelectStmt{Limit: -1}
	if p.acceptKw("distinct") {
		st.Distinct = true
	}
	for {
		if p.peek().Kind == TokOp && p.peek().Text == "*" {
			p.i++
			st.Items = append(st.Items, SelectItem{Star: true})
		} else {
			e, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			item := SelectItem{Expr: e}
			if p.acceptKw("as") {
				alias, err := p.ident()
				if err != nil {
					return nil, err
				}
				item.Alias = alias
			} else if t := p.peek(); t.Kind == TokIdent && !isClauseKw(t.Text) {
				// 省略 AS 的别名，只在不是子句关键字时接受（否则 `SELECT 1 UNION ALL …`
				// 里的 UNION 会被当成别名，后面的 ALL 就炸了）
				item.Alias = t.Text
				p.i++
			}
			st.Items = append(st.Items, item)
		}
		if p.acceptPunct(",") {
			continue
		}
		break
	}
	// SELECT 1 / SELECT version() 这类没有 FROM 的查询，PG 允许，这里也支持
	if !p.isKw("from") {
		if err := p.parseSelectTail(st); err != nil {
			return nil, err
		}
		return st, nil
	}
	p.next()
	if p.peek().Kind == TokPunct && p.peek().Text == "(" && p.peekAt(1).Kind == TokKeyword && strings.EqualFold(p.peekAt(1).Text, "select") {
		sub, err := p.parseSubSelect()
		if err != nil {
			return nil, err
		}
		alias := ""
		if p.acceptKw("as") {
			if alias, err = p.ident(); err != nil {
				return nil, err
			}
		} else if t := p.peek(); t.Kind == TokIdent && !isClauseKw(t.Text) {
			alias = t.Text
			p.i++
		}
		if alias == "" {
			return nil, p.errf("subquery in FROM must have an alias, e.g. FROM (SELECT ...) t")
		}
		st.FromSub = sub
		st.Table = alias
		st.Alias = alias
	} else {
		table, err := p.tableRef()
		if err != nil {
			return nil, err
		}
		st.Table = table
		if p.acceptKw("as") {
			alias, err := p.ident()
			if err != nil {
				return nil, err
			}
			st.Alias = alias
		} else if t := p.peek(); t.Kind == TokIdent && !isClauseKw(t.Text) {
			st.Alias = t.Text
			p.i++
		}
	}
	// 连接链：INNER / LEFT / RIGHT / FULL / CROSS JOIN，可连续书写（左深树）
joinLoop:
	for {
		jn := Join{}
		switch {
		case p.isKw("join"):
			p.i++
		case p.isKw("inner"):
			p.i++
			if err := p.expectKw("join"); err != nil {
				return nil, err
			}
		case p.isKw("left"):
			p.i++
			p.acceptKw("outer")
			if err := p.expectKw("join"); err != nil {
				return nil, err
			}
			jn.Left = true
		case p.isKw("right"):
			p.i++
			p.acceptKw("outer")
			if err := p.expectKw("join"); err != nil {
				return nil, err
			}
			jn.Right = true
		case p.isKw("full"):
			p.i++
			p.acceptKw("outer")
			if err := p.expectKw("join"); err != nil {
				return nil, err
			}
			jn.Full = true
		case p.isKw("cross"):
			p.i++
			if err := p.expectKw("join"); err != nil {
				return nil, err
			}
			jn.Cross = true
		default:
			break joinLoop
		}
		var err error
		if p.peek().Kind == TokPunct && p.peek().Text == "(" {
			sub, err := p.parseSubSelect()
			if err != nil {
				return nil, err
			}
			jn.Sub = sub
			if p.acceptKw("as") {
				if jn.Alias, err = p.ident(); err != nil {
					return nil, err
				}
			} else if t := p.peek(); t.Kind == TokIdent && !isClauseKw(t.Text) {
				jn.Alias = t.Text
				p.i++
			}
			if jn.Alias == "" {
				return nil, p.errf("subquery in JOIN must have an alias")
			}
		} else {
			if jn.Table, err = p.tableRef(); err != nil {
				return nil, err
			}
			if p.acceptKw("as") {
				if jn.Alias, err = p.ident(); err != nil {
					return nil, err
				}
			} else if t := p.peek(); t.Kind == TokIdent && !isClauseKw(t.Text) {
				jn.Alias = t.Text
				p.i++
			}
		}
		if jn.Cross {
			st.Joins = append(st.Joins, jn)
			continue
		}
		if err := p.expectKw("on"); err != nil {
			return nil, err
		}
		on, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		jn.On = on
		st.Joins = append(st.Joins, jn)
	}
	if p.acceptKw("where") {
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		st.Where = e
	}
	if p.acceptKw("group") {
		if err := p.expectKw("by"); err != nil {
			return nil, err
		}
		for {
			col, err := p.qualified()
			if err != nil {
				return nil, err
			}
			st.GroupBy = append(st.GroupBy, col)
			if p.acceptPunct(",") {
				continue
			}
			break
		}
	}
	if p.acceptKw("having") {
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		st.Having = e
	}
	// WINDOW w AS (...) [, w2 AS (...)]：命名窗口，OVER w 引用
	if p.acceptKw("window") {
		st.Windows = map[string]*WindowSpec{}
		for {
			name, err := p.ident()
			if err != nil {
				return nil, err
			}
			if err := p.expectKw("as"); err != nil {
				return nil, err
			}
			spec, err := p.parseWindowSpec()
			if err != nil {
				return nil, err
			}
			spec.Name = ""
			st.Windows[strings.ToLower(name)] = spec
			if p.acceptPunct(",") {
				continue
			}
			break
		}
	}
	if err := p.parseSelectTail(st); err != nil {
		return nil, err
	}
	return st, nil
}

// parseSelectTail 解析 SELECT 的尾部子句：ORDER BY / LIMIT / OFFSET。
// 没有 FROM 的查询（SELECT 1 UNION ALL SELECT 0 ORDER BY 1）也要走这里，
// 否则尾部排序会留给上层去猜，UNION 链就解析不了。
func (p *Parser) parseSelectTail(st *SelectStmt) error {
	if p.acceptKw("order") {
		if err := p.expectKw("by"); err != nil {
			return err
		}
		for {
			// ORDER BY 1 这种按输出列序号排序的写法很常见，保留成文本交给执行器解析
			var col string
			if p.peek().Kind == TokNumber {
				col = p.peek().Text
				p.i++
			} else {
				c, err := p.qualified()
				if err != nil {
					return err
				}
				col = c
			}
			key := OrderKey{Col: col}
			if p.acceptKw("desc") {
				key.Desc = true
			} else {
				p.acceptKw("asc")
			}
			st.OrderBy = append(st.OrderBy, key)
			if p.acceptPunct(",") {
				continue
			}
			break
		}
	}
	if p.acceptKw("limit") {
		if p.peek().Kind == TokParam {
			n, err := p.paramRef()
			if err != nil {
				return err
			}
			st.LimitParam = n
		} else {
			n, err := p.intLit()
			if err != nil {
				return err
			}
			st.Limit = n
		}
		if p.acceptKw("offset") {
			if p.peek().Kind == TokParam {
				o, err := p.paramRef()
				if err != nil {
					return err
				}
				st.OffsetParam = o
			} else {
				o, err := p.intLit()
				if err != nil {
					return err
				}
				st.Offset = o
			}
		}
	} else if p.acceptKw("offset") {
		if p.peek().Kind == TokParam {
			o, err := p.paramRef()
			if err != nil {
				return err
			}
			st.OffsetParam = o
		} else {
			o, err := p.intLit()
			if err != nil {
				return err
			}
			st.Offset = o
		}
	}
	return nil
}

// parseIsolationClause 解析 `ISOLATION LEVEL READ COMMITTED` 这类从句，没写返回空串。
func (p *Parser) parseIsolationClause() (string, error) {
	if !p.acceptKw("isolation") {
		return "", nil
	}
	if err := p.expectKw("level"); err != nil {
		return "", err
	}
	switch {
	case p.acceptKw("serializable"):
		return "serializable", nil
	case p.acceptKw("repeatable"):
		if err := p.expectKw("read"); err != nil {
			return "", err
		}
		return "repeatable read", nil
	case p.acceptKw("read"):
		switch {
		case p.acceptKw("committed"):
			return "read committed", nil
		case p.acceptKw("uncommitted"):
			return "read uncommitted", nil
		}
		return "", p.errf("expected COMMITTED or UNCOMMITTED after READ")
	}
	return "", p.errf("expected ISOLATION LEVEL READ COMMITTED / REPEATABLE READ / SERIALIZABLE")
}

// trySetTransactionIsolation 识别 `SET TRANSACTION ISOLATION LEVEL ...`。
func (p *Parser) trySetTransactionIsolation() (Stmt, bool, error) {
	save := p.i
	p.next() // set
	p.acceptKw("session")
	if !p.acceptKw("transaction") {
		p.i = save
		return nil, false, nil
	}
	iso, err := p.parseIsolationClause()
	if err != nil {
		return nil, true, err
	}
	return &SetIsolationStmt{Level: iso}, true, nil
}

func (p *Parser) numLit() (float64, error) {
	t := p.peek()
	if t.Kind != TokNumber {
		return 0, p.errf("expected number")
	}
	p.i++
	n, err := strconv.ParseFloat(t.Text, 64)
	if err != nil {
		return 0, p.errf("bad number %q", t.Text)
	}
	return n, nil
}

func (p *Parser) intLit() (int, error) {
	t := p.peek()
	if t.Kind != TokNumber {
		return 0, p.errf("expected number")
	}
	p.i++
	n, err := strconv.Atoi(t.Text)
	if err != nil {
		return 0, p.errf("bad integer %q", t.Text)
	}
	return n, nil
}

// ---------- 表达式 ----------

// paramRef 吃掉一个参数占位符（$n 或 ?）并返回它的 1 起序号。
// LIMIT/OFFSET 这类「只收整数」的位置也要支持参数化——分页接口把用户输入
// 直接拼进 SQL 是注入面，这里让调用方老老实实走参数。
func (p *Parser) paramRef() (int, error) {
	t := p.peek()
	if t.Kind != TokParam {
		return 0, p.errf("expected a number or a parameter here")
	}
	p.i++
	if t.Text == "?" {
		p.nparam++
		return p.nparam, nil
	}
	v, err := strconv.Atoi(t.Text)
	if err != nil || v <= 0 {
		return 0, p.errf("bad parameter %q", t.Text)
	}
	return v, nil
}

func (p *Parser) parseExpr() (Expr, error) { return p.parseOr() }

func (p *Parser) parseOr() (Expr, error) {
	l, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.acceptKw("or") {
		r, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		l = &BinaryExpr{Op: "or", L: l, R: r}
	}
	return l, nil
}

func (p *Parser) parseAnd() (Expr, error) {
	l, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	for p.acceptKw("and") {
		r, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		l = &BinaryExpr{Op: "and", L: l, R: r}
	}
	return l, nil
}

func (p *Parser) parseNot() (Expr, error) {
	if p.acceptKw("not") {
		x, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		return &UnaryExpr{Op: "not", X: x}, nil
	}
	return p.parseCmp()
}

func (p *Parser) parseCmp() (Expr, error) {
	l, err := p.parseConcat()
	if err != nil {
		return nil, err
	}
	if p.acceptKw("is") {
		not := p.acceptKw("not")
		if err := p.expectKw("null"); err != nil {
			return nil, err
		}
		return &IsNullExpr{X: l, Not: not}, nil
	}
	if p.isKw("not") {
		// NOT 只有在 NOT IN / NOT BETWEEN / NOT LIKE 里才是比较运算符的一部分；
		// 其它场合（例如 DEFAULT 3 NOT NULL 里的 NOT）属于列约束，要原样留给调用方。
		save := p.i
		p.next()
		if p.acceptKw("in") {
			list, err := p.parseInList()
			if err != nil {
				return nil, err
			}
			return &InExpr{X: l, List: list, Not: true}, nil
		}
		if p.acceptKw("between") {
			return p.parseBetween(l, true)
		}
		if p.acceptKw("like") {
			r, err := p.parseAdd()
			if err != nil {
				return nil, err
			}
			be := &BinaryExpr{Op: "notlike", L: l, R: r}
			if p.acceptKw("escape") {
				esc, err := p.parseAdd()
				if err != nil {
					return nil, err
				}
				be.Escape = esc
			}
			return be, nil
		}
		p.i = save
	}
	if p.acceptKw("in") {
		list, err := p.parseInList()
		if err != nil {
			return nil, err
		}
		return &InExpr{X: l, List: list}, nil
	}
	if p.acceptKw("between") {
		return p.parseBetween(l, false)
	}
	if p.acceptKw("like") {
		r, err := p.parseAdd()
		if err != nil {
			return nil, err
		}
		be := &BinaryExpr{Op: "like", L: l, R: r}
		if p.acceptKw("escape") {
			esc, err := p.parseAdd()
			if err != nil {
				return nil, err
			}
			be.Escape = esc
		}
		return be, nil
	}
	t := p.peek()
	if t.Kind == TokOp {
		switch t.Text {
		case "=", "<>", "!=", "<", "<=", ">", ">=":
			p.i++
			r, err := p.parseAdd()
			if err != nil {
				return nil, err
			}
			op := t.Text
			if op == "!=" {
				op = "<>"
			}
			return &BinaryExpr{Op: op, L: l, R: r}, nil
		}
	}
	return l, nil
}

func (p *Parser) parseInList() ([]Expr, error) {
	if p.peekAt(1).Kind == TokKeyword && strings.EqualFold(p.peekAt(1).Text, "select") {
		sel, err := p.parseSubSelect()
		if err != nil {
			return nil, err
		}
		return []Expr{&SubqueryExpr{Sel: sel}}, nil
	}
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
		if p.acceptPunct(",") {
			continue
		}
		break
	}
	if err := p.expectPunct(")"); err != nil {
		return nil, err
	}
	return list, nil
}

func (p *Parser) parseBetween(l Expr, not bool) (Expr, error) {
	lo, err := p.parseAdd()
	if err != nil {
		return nil, err
	}
	if err := p.expectKw("and"); err != nil {
		return nil, err
	}
	hi, err := p.parseAdd()
	if err != nil {
		return nil, err
	}
	return &BetweenExpr{X: l, Lo: lo, Hi: hi, Not: not}, nil
}

// parseConcat 处理字符串连接 `||`：优先级比 + - 低、比比较运算高（与 PG 一致）。
func (p *Parser) parseConcat() (Expr, error) {
	l, err := p.parseAdd()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		if t.Kind == TokOp && t.Text == "||" {
			p.i++
			r, err := p.parseAdd()
			if err != nil {
				return nil, err
			}
			l = &BinaryExpr{Op: "||", L: l, R: r}
			continue
		}
		return l, nil
	}
}

func (p *Parser) parseAdd() (Expr, error) {
	l, err := p.parseMul()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		if t.Kind == TokOp && (t.Text == "+" || t.Text == "-") {
			p.i++
			r, err := p.parseMul()
			if err != nil {
				return nil, err
			}
			l = &BinaryExpr{Op: t.Text, L: l, R: r}
			continue
		}
		return l, nil
	}
}

func (p *Parser) parseMul() (Expr, error) {
	l, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		if t.Kind == TokOp && (t.Text == "*" || t.Text == "/" || t.Text == "%") {
			p.i++
			r, err := p.parseUnary()
			if err != nil {
				return nil, err
			}
			l = &BinaryExpr{Op: t.Text, L: l, R: r}
			continue
		}
		return l, nil
	}
}

func (p *Parser) parseUnary() (Expr, error) {
	t := p.peek()
	if t.Kind == TokOp && (t.Text == "-" || t.Text == "+") {
		p.i++
		x, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		if t.Text == "+" {
			return x, nil
		}
		return &UnaryExpr{Op: "-", X: x}, nil
	}
	x, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}
	return p.parseCasts(x)
}

// parseCasts 吃掉跟在表达式后面的 ::type [ (n[,m]) ]，可连写（a::int::text）。
// 优先级按 PG：比算术、比较都高，所以挂在 parsePrimary 之上、parseMul 之下。
// parseCase 解析 CASE 表达式（CASE 关键字已被吃掉）：
//
//	CASE x WHEN v THEN r [WHEN ...] [ELSE e] END     简易形式
//	CASE WHEN cond THEN r [WHEN ...] [ELSE e] END    搜索形式
//
// 两种形式都降成内部函数 __case（Args 两两成对：条件, 结果；HasElse 表示末尾挂着 ELSE），
// 简易形式把 "x WHEN v" 改写成 "x = v"。见 ast.go 里 FuncExpr.HasElse 的注释。
func (p *Parser) parseCase() (Expr, error) {
	var operand Expr
	var err error
	if !p.isKw("when") {
		operand, err = p.parseExpr()
		if err != nil {
			return nil, err
		}
	}
	fe := &FuncExpr{Name: "__case", Scalar: true}
	for p.acceptKw("when") {
		cond, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		if err := p.expectKw("then"); err != nil {
			return nil, err
		}
		val, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		if operand != nil {
			cond = &BinaryExpr{Op: "=", L: operand, R: cond}
		}
		fe.Args = append(fe.Args, cond, val)
	}
	if len(fe.Args) == 0 {
		return nil, p.errf("CASE needs at least one WHEN ... THEN branch")
	}
	if p.acceptKw("else") {
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		fe.Args = append(fe.Args, e)
		fe.HasElse = true
	}
	if err := p.expectKw("end"); err != nil {
		return nil, err
	}
	return fe, nil
}

func (p *Parser) parseCasts(x Expr) (Expr, error) {
	for p.acceptPunct("::") {
		name, err := p.ident()
		if err != nil {
			return nil, err
		}
		// pg_catalog.text 这种带模式限定的，取最后一段
		for p.acceptPunct(".") {
			last, err := p.ident()
			if err != nil {
				return nil, err
			}
			name = last
		}
		// 类型修饰 varchar(20) / decimal(10,2)：只用于 DDL 语义，cast 时忽略位数
		if p.acceptPunct("(") {
			for {
				if p.peek().Kind == TokEOF {
					return nil, p.errf("unterminated type modifier for %q", name)
				}
				if p.acceptPunct(")") {
					break
				}
				p.i++
			}
		}
		x = &CastExpr{X: x, Type: strings.ToLower(name)}
	}
	return x, nil
}

func (p *Parser) parsePrimary() (Expr, error) {
	t := p.peek()
	switch t.Kind {
	case TokNumber:
		p.i++
		f, err := ParseNumber(t.Text)
		if err != nil {
			return nil, err
		}
		// 无小数点按整数，避免 COUNT 之类出现 1 显示成 1.0
		if !strings.Contains(t.Text, ".") {
			n, err := strconv.ParseInt(t.Text, 10, 64)
			if err == nil {
				return &LitExpr{V: IntVal(n)}, nil
			}
		}
		return &LitExpr{V: FloatVal(f)}, nil
	case TokString:
		p.i++
		return &LitExpr{V: TextVal(t.Text)}, nil
	case TokParam:
		p.i++
		n := 0
		if t.Text == "?" {
			p.nparam++
			n = p.nparam
		} else {
			v, err := strconv.Atoi(t.Text)
			if err != nil || v <= 0 {
				return nil, p.errf("bad parameter %q", t.Text)
			}
			n = v
		}
		return &ParamExpr{N: n}, nil
	case TokPunct:
		if t.Text == "(" && p.peekAt(1).Kind == TokKeyword && strings.EqualFold(p.peekAt(1).Text, "select") {
			sel, err := p.parseSubSelect()
			if err != nil {
				return nil, err
			}
			return &SubqueryExpr{Sel: sel}, nil
		}
		if t.Text == "(" {
			p.i++
			e, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			if err := p.expectPunct(")"); err != nil {
				return nil, err
			}
			return e, nil
		}
	case TokKeyword:
		switch strings.ToLower(t.Text) {
		case "case":
			p.i++
			return p.parseCase()
		case "true":
			p.i++
			return &LitExpr{V: BoolVal(true)}, nil
		case "false":
			p.i++
			return &LitExpr{V: BoolVal(false)}, nil
		case "null":
			p.i++
			return &LitExpr{V: NullVal()}, nil
		case "exists":
			if p.peekAt(1).Kind == TokPunct && p.peekAt(1).Text == "(" {
				p.i++
				sel, err := p.parseSubSelect()
				if err != nil {
					return nil, err
				}
				return &ExistsExpr{Sel: sel}, nil
			}
		}
		fallthrough
	case TokIdent:
		name := t.Text
		// CASE 不在关键字表里（历史上有当列名用的），这里按语句形状认它：只要后面不是
		// "." 限定（t.case）就当 CASE 表达式。列名真叫 case 的请加引号——主流库同理。
		if strings.EqualFold(name, "case") {
			if n := p.peekAt(1); !(n.Kind == TokPunct && n.Text == ".") {
				p.i++
				return p.parseCase()
			}
		}
		// MATCH(col) AGAINST('词')：全文检索谓词
		if strings.EqualFold(name, "match") && p.peekAt(1).Kind == TokPunct && p.peekAt(1).Text == "(" {
			p.i++
			if err := p.expectPunct("("); err != nil {
				return nil, err
			}
			col, err := p.ident()
			if err != nil {
				return nil, err
			}
			if err := p.expectPunct(")"); err != nil {
				return nil, err
			}
			if !p.isKw("against") {
				return nil, p.errf("expected AGAINST after MATCH(col)")
			}
			p.i++
			if err := p.expectPunct("("); err != nil {
				return nil, err
			}
			qt, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			lit, ok := qt.(*LitExpr)
			if !ok || lit.V.K != KText {
				return nil, p.errf("AGAINST expects a text literal")
			}
			if err := p.expectPunct(")"); err != nil {
				return nil, err
			}
			return &MatchExpr{Col: col, Query: lit.V.S}, nil
		}
		p.i++
		if p.peek().Kind == TokPunct && p.peek().Text == "(" {
			p.i++
			fn := strings.ToLower(name)
			if !AggName(fn) && !ScalarFuncs[fn] && !WindowName(fn) {
				return nil, p.errf("unsupported function %q", name)
			}
			fe := &FuncExpr{Name: fn, Scalar: ScalarFuncs[fn]}
			// COUNT(DISTINCT x) / SUM(DISTINCT x)：DISTINCT 写在参数前
			if p.isKw("distinct") && AggName(fn) {
				p.i++
				fe.Distinct = true
			}
			switch {
			case p.peek().Kind == TokPunct && p.peek().Text == ")" && (fe.Scalar || WindowName(fn)):
				// 零参函数：version() / now() / row_number()
				p.i++
			case p.peek().Kind == TokOp && p.peek().Text == "*":
				p.i++
				fe.Star = true
				if err := p.expectPunct(")"); err != nil {
					return nil, err
				}
			default:
				// 多参数：LAG(x, 1, 0) / LEAD(x, 2)
				for {
					arg, err := p.parseExpr()
					if err != nil {
						return nil, err
					}
					fe.Args = append(fe.Args, arg)
					if p.acceptPunct(",") {
						continue
					}
					break
				}
				fe.Arg = fe.Args[0]
				if err := p.expectPunct(")"); err != nil {
					return nil, err
				}
			}
			if !AggName(fn) && !ScalarFuncs[fn] && !p.isKw("over") {
				return nil, p.errf("%s() is a window function, it needs OVER (...)", name)
			}
			if p.acceptKw("over") {
				if !WindowName(fn) {
					return nil, p.errf("function %q is not supported as a window function", name)
				}
				spec, err := p.parseWindowSpec()
				if err != nil {
					return nil, err
				}
				return &WindowExpr{Fn: fe, Spec: spec}, nil
			}
			return fe, nil
		}
		// 表名限定列：t.col 同时保留限定名，JOIN 时按限定名消歧
		if p.peek().Kind == TokPunct && p.peek().Text == "." {
			p.i++
			col, err := p.ident()
			if err != nil {
				return nil, err
			}
			return &ColExpr{Name: col, Qual: name}, nil
		}
		return &ColExpr{Name: name}, nil
	}
	return nil, p.errf("unexpected %q in expression", t.Text)
}

// qualified 读一个可能带表限定的列名（t.col），返回原文 "t.col" 或 "col"。
func (p *Parser) qualified() (string, error) {
	name, err := p.ident()
	if err != nil {
		return "", err
	}
	if p.peek().Kind == TokPunct && p.peek().Text == "." {
		p.i++
		col, err := p.ident()
		if err != nil {
			return "", err
		}
		return name + "." + col, nil
	}
	return name, nil
}

// isClauseKw 判断某个词是不是会跟在 FROM 后面的子句关键字，
// 用它来区分「表别名」和「下一个子句」。
func isClauseKw(s string) bool {
	switch strings.ToLower(s) {
	case "where", "group", "order", "limit", "offset", "join", "inner", "left", "right",
		"full", "cross", "on", "having", "union", "intersect", "except", "all", "distinct",
		"for", "as", "window", "returning", "using", "natural":
		return true
	}
	return false
}

// parseGrant 解析 GRANT/REVOKE 的两种形状：
//
//	GRANT priv[, priv] ON table TO role      表级授权
//	GRANT roleA TO roleB                     角色继承
//
// 两种形状靠有没有 ON 区分；ON 的后面既可能是表名也可能是 *（全库）。
func (p *Parser) parseGrant(revoke bool) (Stmt, error) {
	p.i++ // GRANT / REVOKE
	st := &GrantStmt{Revoke: revoke}
	// 先读一串权限词或角色名，读到 ON 或 TO 为止。
	var words []string
	readWords := func() error {
		for {
			t := p.peek()
			if t.Kind != TokIdent && t.Kind != TokKeyword {
				return p.errf("expected privilege or role name")
			}
			w := t.Text
			if strings.EqualFold(w, "on") || strings.EqualFold(w, "to") || strings.EqualFold(w, "from") {
				return nil
			}
			words = append(words, w)
			p.i++
			if p.acceptPunct(",") {
				continue
			}
			if p.peek().Kind == TokPunct && p.peek().Text == "," {
				p.i++
				continue
			}
			return nil
		}
	}
	if err := readWords(); err != nil {
		return nil, err
	}
	if len(words) == 0 {
		return nil, p.errf("GRANT needs at least one privilege or role")
	}
	if p.acceptKw("on") {
		// 表级授权：GRANT SELECT ON t TO r
		if p.peek().Kind == TokOp && p.peek().Text == "*" { // 全库通配：ON *
			p.i++
			st.Table = "*"
		} else {
			tbl, err := p.tableRef()
			if err != nil {
				return nil, err
			}
			st.Table = tbl
		}
		if revoke {
			if !p.acceptKw("from") {
				return nil, p.errf("expected FROM <role>")
			}
		} else if !p.acceptKw("to") {
			return nil, p.errf("expected TO <role>")
		}
		role, err := p.ident()
		if err != nil {
			return nil, err
		}
		privs, err := normalizePrivs(words)
		if err != nil {
			return nil, err
		}
		st.Privs = privs
		st.ToRole = role
		return st, nil
	}
	// 角色继承：GRANT r1 TO r2 / REVOKE r1 FROM r2
	if len(words) != 1 {
		return nil, p.errf("role inheritance takes exactly one role on each side")
	}
	if revoke {
		if !p.acceptKw("from") {
			return nil, p.errf("expected FROM <role> for REVOKE")
		}
	} else if !p.acceptKw("to") {
		return nil, p.errf("expected TO <role>")
	}
	member, err := p.ident()
	if err != nil {
		return nil, err
	}
	st.FromRole = words[0]
	st.ToMember = member
	st.Privs = []string{"role"}
	return st, nil
}
