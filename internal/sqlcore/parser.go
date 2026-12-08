package sqlcore

import (
	"fmt"
	"strconv"
	"strings"
)

// Parse 把一条 SQL 语句解析成语法树。只支持这个子集，其余明确报错，
// 不做「静默忽略」——客户端应当立刻知道哪条不支持。
func Parse(src string) (Stmt, error) {
	toks, err := Lex(src)
	if err != nil {
		return nil, err
	}
	p := &Parser{toks: toks}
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

// parseSubSelect 解析已经看到 "(" 的子查询：吞掉左括号，解析 SELECT，吞掉右括号。
func (p *Parser) parseSubSelect() (*SelectStmt, error) {
	if err := p.expectPunct("("); err != nil {
		return nil, err
	}
	st, err := p.parseSelect()
	if err != nil {
		return nil, err
	}
	sel, ok := st.(*SelectStmt)
	if !ok {
		return nil, p.errf("only SELECT is allowed in a subquery")
	}
	if err := p.expectPunct(")"); err != nil {
		return nil, err
	}
	return sel, nil
}

// parseWindowSpec 解析 OVER 后面的窗口定义：PARTITION BY 列 [ORDER BY 列]。
func (p *Parser) parseWindowSpec() (*WindowSpec, error) {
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
	if err := p.expectPunct(")"); err != nil {
		return nil, err
	}
	return spec, nil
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

func (p *Parser) parseStmt() (Stmt, error) {
	t := p.peek()
	if t.Kind != TokKeyword && t.Kind != TokIdent {
		return nil, p.errf("expected statement")
	}
	switch strings.ToLower(t.Text) {
	case "select":
		return p.parseSelect()
	case "insert":
		return p.parseInsert()
	case "update":
		return p.parseUpdate()
	case "delete":
		return p.parseDelete()
	case "create":
		return p.parseCreate()
	case "drop":
		return p.parseDrop()
	case "begin":
		p.i++
		p.acceptKw("transaction")
		return &BeginStmt{}, nil
	case "start":
		p.i++
		if err := p.expectKw("transaction"); err != nil {
			return nil, err
		}
		return &BeginStmt{}, nil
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
		return &RollbackStmt{}, nil
	case "set":
		// SET 的语法太杂（SET x = y / SET x TO y / SET TIME ZONE ...），
		// 这里不求值也不校验，整条当无操作处理，原文留作日志。
		return &SetStmt{Text: p.rest()}, nil
	case "reset":
		return &SetStmt{Text: p.rest()}, nil
	case "show":
		p.i++
		name, err := p.ident()
		if err != nil {
			return nil, err
		}
		// SHOW COLUMNS FROM t 等价于 DESCRIBE t：客户端习惯不一样，两种都认
		if strings.EqualFold(name, "columns") {
			p.acceptKw("from")
			tbl, err := p.ident()
			if err != nil {
				return nil, err
			}
			return &DescribeStmt{Table: tbl}, nil
		}
		return &ShowStmt{Name: name}, nil
	case "describe", "desc":
		p.i++
		tbl, err := p.ident()
		if err != nil {
			return nil, err
		}
		return &DescribeStmt{Table: tbl}, nil
	case "analyze":
		p.i++
		st := &AnalyzeStmt{}
		if p.peek().Kind == TokIdent || p.peek().Kind == TokKeyword {
			if !isClauseKw(p.peek().Text) {
				tbl, err := p.ident()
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
	p.next() // create
	if p.acceptKw("index") {
		return p.parseCreateIndex()
	}
	if p.acceptKw("unique") {
		// 二级索引在引擎里是等值键，天然唯一化，UNIQUE 只是把它说清楚。
		if err := p.expectKw("index"); err != nil {
			return nil, err
		}
		return p.parseCreateIndex()
	}
	if err := p.expectKw("table"); err != nil {
		return nil, fmt.Errorf("%w", err)
	}
	name, err := p.ident()
	if err != nil {
		return nil, err
	}
	if err := p.expectPunct("("); err != nil {
		return nil, err
	}
	st := &CreateTableStmt{Name: name}
	for {
		col, err := p.ident()
		if err != nil {
			return nil, err
		}
		typ, err := p.parseType()
		if err != nil {
			return nil, err
		}
		def := ColDef{Name: col, Type: typ}
		if p.acceptKw("primary") {
			if err := p.expectKw("key"); err != nil {
				return nil, err
			}
			if st.Primary != "" {
				return nil, p.errf("multiple primary keys are not supported")
			}
			st.Primary = col
			def.NotNull = true
		}
		if p.acceptKw("unique") {
			// 列级 UNIQUE：建二级索引并在写入时强制
			def.Unique = true
		}
		if p.acceptKw("not") {
			if err := p.expectKw("null"); err != nil {
				return nil, err
			}
			def.NotNull = true
		}
		if p.acceptKw("check") {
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
		}
		if p.acceptKw("default") {
			if _, err := p.parseExpr(); err != nil {
				return nil, err
			}
		}
		if p.acceptKw("references") {
			parent, err := p.ident()
			if err != nil {
				return nil, err
			}
			col := ""
			if p.acceptPunct("(") {
				if col, err = p.ident(); err != nil {
					return nil, err
				}
				if err := p.expectPunct(")"); err != nil {
					return nil, err
				}
			}
			def.Ref = parent
			if col != "" {
				def.Ref = parent + "." + col
			}
			// ON DELETE / ON UPDATE 子句：只支持默认的 RESTRICT 语义
			for p.isKw("on") {
				p.i++
				if !p.acceptKw("delete") && !p.acceptKw("update") {
					return nil, p.errf("expected DELETE or UPDATE after ON")
				}
				switch {
				case p.acceptKw("restrict"):
				case p.acceptKw("no"):
					if err := p.expectKw("action"); err != nil {
						return nil, err
					}
				case p.acceptKw("cascade"), p.acceptKw("set"):
					return nil, p.errf("only ON DELETE RESTRICT is supported for foreign keys")
				default:
					return nil, p.errf("unsupported foreign key action")
				}
			}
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
	name, err := p.ident()
	if err != nil {
		return nil, err
	}
	if p.acceptKw("on") {
		return p.parseCreateIndexBody(name)
	}
	// 兼容 CREATE INDEX ON t (c) 省略索引名
	return p.parseCreateIndexBody("")
}

func (p *Parser) parseCreateIndexBody(name string) (Stmt, error) {
	table, err := p.ident()
	if err != nil {
		return nil, err
	}
	if err := p.expectPunct("("); err != nil {
		return nil, err
	}
	st := &CreateIndexStmt{Name: name, Table: table}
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
	p.next() // drop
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
	name, err := p.ident()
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
	table, err := p.ident()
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
	return st, nil
}

func (p *Parser) parseUpdate() (Stmt, error) {
	p.next() // update
	table, err := p.ident()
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
	table, err := p.ident()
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

func (p *Parser) parseSelect() (Stmt, error) {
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
			} else if t := p.peek(); t.Kind == TokIdent {
				// 省略 AS 的别名，只在不是关键字时接受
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
		table, err := p.ident()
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
	// 连接链：INNER / LEFT [OUTER] JOIN，可连续书写（左深树）
joinLoop:
	for {
		left := false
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
			left = true
		case p.isKw("right"), p.isKw("full"):
			return nil, p.errf("only INNER and LEFT JOIN are supported")
		case p.isKw("cross"):
			return nil, p.errf("CROSS JOIN is not supported, use JOIN ... ON")
		default:
			break joinLoop
		}
		tbl, err := p.ident()
		if err != nil {
			return nil, err
		}
		jn := Join{Table: tbl, Left: left}
		if p.acceptKw("as") {
			if jn.Alias, err = p.ident(); err != nil {
				return nil, err
			}
		} else if t := p.peek(); t.Kind == TokIdent && !isClauseKw(t.Text) {
			jn.Alias = t.Text
			p.i++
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
	if p.acceptKw("order") {
		if err := p.expectKw("by"); err != nil {
			return nil, err
		}
		for {
			col, err := p.qualified()
			if err != nil {
				return nil, err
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
		n, err := p.intLit()
		if err != nil {
			return nil, err
		}
		st.Limit = n
		if p.acceptKw("offset") {
			o, err := p.intLit()
			if err != nil {
				return nil, err
			}
			st.Offset = o
		}
	} else if p.acceptKw("offset") {
		o, err := p.intLit()
		if err != nil {
			return nil, err
		}
		st.Offset = o
	}
	return st, nil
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
	l, err := p.parseAdd()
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
	if p.acceptKw("not") {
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
			return &BinaryExpr{Op: "notlike", L: l, R: r}, nil
		}
		return nil, p.errf("unexpected NOT")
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
		return &BinaryExpr{Op: "like", L: l, R: r}, nil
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
	return p.parsePrimary()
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
		p.i++
		if p.peek().Kind == TokPunct && p.peek().Text == "(" {
			p.i++
			fn := strings.ToLower(name)
			if !AggName(fn) && !ScalarFuncs[fn] && !WindowName(fn) {
				return nil, p.errf("unsupported function %q", name)
			}
			fe := &FuncExpr{Name: fn, Scalar: ScalarFuncs[fn]}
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
				arg, err := p.parseExpr()
				if err != nil {
					return nil, err
				}
				fe.Arg = arg
				if p.acceptKw("distinct") {
					return nil, p.errf("COUNT(DISTINCT ...) is not supported")
				}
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
		"full", "cross", "on", "having", "union", "for", "as":
		return true
	}
	return false
}
