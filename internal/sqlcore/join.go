package sqlcore

// 关系层：多表连接。
//
// 设计取舍写在这里，避免误用：
//   - 只支持 INNER JOIN 与 LEFT [OUTER] JOIN，左深树，ON 必须是若干「列 = 列」用 AND 串起来；
//   - 每一侧都是全表扫描 + 哈希连接，没有「索引驱动的连接」，中小表够用，大表要等后续迭代；
//   - WHERE 按「引用到的表」拆成分阶段谓词：只涉及基表的部分下推给基表扫描（能走主键/二级索引），
//     涉及第 i 张表的部分在完成第 i 次连接后立刻过滤；
//   - 没有子查询、派生表、RIGHT/FULL/CROSS JOIN，遇到就明确报错，不返回错结果。

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// joinTable 是连接链里的一张表。base 在 tables[0]。
type joinTable struct {
	name  string
	alias string
	sc    *Schema
	cols  []string           // 列名，保持声明顺序
	key   string             // 合并视图里的限定前缀（别名优先，否则表名），小写
	rows  []map[string]Value // 非 nil 表示派生表：行已经算好，不再落库读
}

// joinCtx 是连接查询的解析上下文：表清单 + 列名归属表。
type joinCtx struct {
	tables []*joinTable
	owners map[string][]int // 小写列名 -> 拥有该列的表序号
}

// jRow 是一行连接结果：per 保留每张表各自的值（SELECT * 要用），m 是求值用的合并视图。
type jRow struct {
	per []map[string]Value
	m   map[string]Value
}

func (s *Session) loadJoinCtx(x *SelectStmt, args []Value) (*joinCtx, error) {
	ctx := &joinCtx{owners: map[string][]int{}}

	register := func(t *joinTable, name string) error {
		t.key = strings.ToLower(name)
		for _, c := range t.sc.Columns {
			t.cols = append(t.cols, c.Name)
		}
		if len(t.cols) == 0 || !containsFold(t.cols, "id") {
			if _, ok := t.sc.colType("id"); ok {
				t.cols = append(t.cols, "id")
			}
		}
		idx := len(ctx.tables)
		for _, other := range ctx.tables {
			if other.key == t.key || strings.EqualFold(other.name, name) && other.alias == "" {
				return fmt.Errorf("sql: table name or alias %q is used more than once in FROM", t.key)
			}
		}
		ctx.tables = append(ctx.tables, t)
		for _, c := range t.cols {
			lc := strings.ToLower(c)
			if idxs, ok := ctx.owners[lc]; ok {
				if len(idxs) > 0 && idxs[len(idxs)-1] == idx {
					continue
				}
				ctx.owners[lc] = append(idxs, idx)
			} else {
				ctx.owners[lc] = []int{idx}
			}
		}
		return nil
	}

	add := func(name, alias string) error {
		sc, err := s.loadSchema(name)
		if err != nil {
			return err
		}
		label := name
		if alias != "" {
			label = alias
		}
		return register(&joinTable{name: name, alias: alias, sc: sc}, label)
	}

	// 派生表：先把子查询跑出来，再把结果当成一张「内存表」参与后续 JOIN，
	// 列类型按结果值推断（文本/整数/浮点），没有主键。
	addDerived := func(sub *SelectStmt, alias string) error {
		res, err := s.selectRows(sub, args)
		if err != nil {
			return err
		}
		sc := &Schema{Table: alias}
		rows := make([]map[string]Value, 0, len(res.Rows))
		types := make([]string, len(res.Columns))
		for i := range res.Columns {
			types[i] = "text"
		}
		for _, r := range res.Rows {
			m := make(map[string]Value, len(res.Columns))
			for i, c := range res.Columns {
				v := NullVal()
				if i < len(r) {
					v = r[i]
				}
				m[strings.ToLower(c)] = v
				switch v.K {
				case KInt:
					types[i] = "int"
				case KFloat:
					if types[i] != "int" {
						types[i] = "float"
					}
				case KBool:
					if types[i] == "text" {
						types[i] = "bool"
					}
				}
			}
			rows = append(rows, m)
		}
		for i, c := range res.Columns {
			sc.Columns = append(sc.Columns, ColDef{Name: c, Type: types[i]})
		}
		t := &joinTable{name: alias, alias: alias, sc: sc, rows: rows}
		return register(t, alias)
	}

	if x.FromSub != nil {
		if err := addDerived(x.FromSub, x.Alias); err != nil {
			return nil, err
		}
	} else if err := add(x.Table, x.Alias); err != nil {
		return nil, err
	}
	for _, jn := range x.Joins {
		if err := add(jn.Table, jn.Alias); err != nil {
			return nil, err
		}
	}
	return ctx, nil
}

// resolve 把列引用定位到 (表序号, 列名)，并处理歧义。
func (c *joinCtx) resolve(col *ColExpr) (int, string, error) {
	if col.Qual != "" {
		for i, t := range c.tables {
			if t.key == strings.ToLower(col.Qual) || strings.EqualFold(t.name, col.Qual) {
				if !containsFold(t.cols, col.Name) {
					return 0, "", &ErrNoColumn{Name: col.Name, Table: t.name}
				}
				return i, col.Name, nil
			}
		}
		return 0, "", fmt.Errorf("sql: missing FROM-clause entry for table %q", col.Qual)
	}
	idxs := c.owners[strings.ToLower(col.Name)]
	switch len(idxs) {
	case 0:
		return 0, "", &ErrNoColumn{Name: col.Name, Table: c.tables[0].name}
	case 1:
		return idxs[0], col.Name, nil
	default:
		names := make([]string, 0, len(idxs))
		for _, i := range idxs {
			names = append(names, c.tables[i].key)
		}
		return 0, "", fmt.Errorf("sql: column reference %q is ambiguous, qualify it with one of: %s",
			col.Name, strings.Join(names, ", "))
	}
}

// mkey 返回某表某列在合并视图里的键（限定名形式）。
func (c *joinCtx) mkey(tab int, col string) string {
	return c.tables[tab].key + "." + strings.ToLower(col)
}

// newRow 用每张表的原始值构造一行，同时生成求值用的合并视图：
// 限定名（t.col）总是写入；非限定名只在全查询里唯一时才写入，避免静默取错表的列。
func (c *joinCtx) newRow(per []map[string]Value) *jRow {
	m := make(map[string]Value, 16)
	for i, vals := range per {
		t := c.tables[i]
		for _, col := range t.cols {
			v, ok := vals[strings.ToLower(col)]
			if !ok {
				v = NullVal()
			}
			m[c.mkey(i, col)] = v
			if len(c.owners[strings.ToLower(col)]) == 1 {
				m[strings.ToLower(col)] = v
			}
		}
	}
	return &jRow{per: per, m: m}
}

// value 取投影值：star 走 per[表]，表达式走合并视图求值。
func (r *jRow) value(tab int, col string) Value {
	if vals := r.per[tab]; vals != nil {
		if v, ok := vals[strings.ToLower(col)]; ok {
			return v
		}
	}
	return NullVal()
}

// scanTable 读一张表的全部行（受 maxScanRows 限制），值统一挂到小写列名上。
func (s *Session) scanTable(idx int, ctx *joinCtx) ([]map[string]Value, error) {
	t := ctx.tables[idx]
	if t.rows != nil {
		return t.rows, nil
	}
	rows, err := s.scanAll(t.name, nil, nil, true)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]Value, 0, len(rows))
	for _, r := range rows {
		vals := t.sc.typedVals(r.Doc)
		lower := make(map[string]Value, len(vals)+1)
		for k, v := range vals {
			lower[strings.ToLower(k)] = v
		}
		if _, ok := lower["id"]; !ok {
			lower["id"] = TextVal(r.ID)
		}
		out = append(out, lower)
	}
	return out, nil
}

func nullRow(cols []string) map[string]Value {
	m := make(map[string]Value, len(cols))
	for _, c := range cols {
		m[strings.ToLower(c)] = NullVal()
	}
	return m
}

// splitConjuncts 把顶层 AND 拆成一组谓词，供分阶段下推使用。
func splitConjuncts(e Expr) []Expr {
	if e == nil {
		return nil
	}
	if b, ok := e.(*BinaryExpr); ok && b.Op == "and" {
		return append(splitConjuncts(b.L), splitConjuncts(b.R)...)
	}
	return []Expr{e}
}

func andAll(list []Expr) Expr {
	if len(list) == 0 {
		return nil
	}
	out := list[0]
	for _, e := range list[1:] {
		out = &BinaryExpr{Op: "and", L: out, R: e}
	}
	return out
}

// stageOf 返回一个谓词最早可以在第几张表连接完成后求值。
func (c *joinCtx) stageOf(e Expr) (int, error) {
	stage := 0
	for _, col := range walkCols(e) {
		idx, _, err := c.resolve(col)
		if err != nil {
			return 0, err
		}
		if idx > stage {
			stage = idx
		}
	}
	return stage, nil
}

// walkCols 深度遍历表达式里的列引用。
func walkCols(e Expr) []*ColExpr {
	var out []*ColExpr
	var walk func(Expr)
	walk = func(x Expr) {
		switch v := x.(type) {
		case nil:
			return
		case *ColExpr:
			out = append(out, v)
		case *UnaryExpr:
			walk(v.X)
		case *BinaryExpr:
			walk(v.L)
			walk(v.R)
		case *InExpr:
			walk(v.X)
			for _, it := range v.List {
				walk(it)
			}
		case *BetweenExpr:
			walk(v.X)
			walk(v.Lo)
			walk(v.Hi)
		case *IsNullExpr:
			walk(v.X)
		case *FuncExpr:
			if v.Arg != nil {
				walk(v.Arg)
			}
		}
	}
	walk(e)
	return out
}

// joinConds 解析 ON：只接受「列 = 列」用 AND 组合的等值条件。
// 返回右表的列名与左表在合并视图里的键。
func (c *joinCtx) joinConds(on Expr, right int) (rightCols []string, leftKeys []string, err error) {
	for _, conj := range splitConjuncts(on) {
		b, ok := conj.(*BinaryExpr)
		if !ok || b.Op != "=" {
			return nil, nil, fmt.Errorf("sql: JOIN ON only supports equality between two columns")
		}
		lc, okL := b.L.(*ColExpr)
		rc, okR := b.R.(*ColExpr)
		if !okL || !okR {
			return nil, nil, fmt.Errorf("sql: JOIN ON only supports column = column")
		}
		lt, lcol, err := c.resolve(lc)
		if err != nil {
			return nil, nil, err
		}
		rt, rcol, err := c.resolve(rc)
		if err != nil {
			return nil, nil, err
		}
		switch {
		case rt == right && lt != right:
			rightCols = append(rightCols, rcol)
			leftKeys = append(leftKeys, c.mkey(lt, lcol))
		case lt == right && rt != right:
			rightCols = append(rightCols, lcol)
			leftKeys = append(leftKeys, c.mkey(rt, rcol))
		default:
			return nil, nil, fmt.Errorf("sql: JOIN ON must compare a column of %q with a column already joined",
				c.tables[right].key)
		}
	}
	if len(rightCols) == 0 {
		return nil, nil, fmt.Errorf("sql: JOIN requires an ON condition")
	}
	return rightCols, leftKeys, nil
}

// joinRows 执行连接链，返回连接完成后、尚未投影的行。
func (s *Session) joinRows(ctx *joinCtx, x *SelectStmt, args []Value) ([]*jRow, error) {
	conjuncts := splitConjuncts(x.Where)
	stages := make([]int, len(conjuncts))
	for i, c := range conjuncts {
		st, err := ctx.stageOf(c)
		if err != nil {
			return nil, err
		}
		stages[i] = st
	}

	// 基表：只涉及基表的谓词下推给它，能走主键/二级索引
	var basePred []Expr
	for i, c := range conjuncts {
		if stages[i] == 0 {
			basePred = append(basePred, c)
		}
	}
	rows := make([]*jRow, 0, 64)
	if ctx.tables[0].rows != nil {
		// 派生表基表：行已在内存里，谓词直接对行求值
		pred := andAll(basePred)
		for _, vals := range ctx.tables[0].rows {
			if pred != nil {
				t, known, err := evalBool(pred, vals, args)
				if err != nil {
					return nil, err
				}
				if !known || !t {
					continue
				}
			}
			per := make([]map[string]Value, len(ctx.tables))
			per[0] = vals
			rows = append(rows, ctx.newRow(per))
		}
	} else {
		baseRows, err := s.match(x.Table, ctx.tables[0].sc, andAll(basePred), args, true)
		if err != nil {
			return nil, err
		}
		for _, r := range baseRows {
			vals := ctx.tables[0].sc.typedVals(r.Doc)
			lower := make(map[string]Value, len(vals)+1)
			for k, v := range vals {
				lower[strings.ToLower(k)] = v
			}
			if _, ok := lower["id"]; !ok {
				lower["id"] = TextVal(r.ID)
			}
			per := make([]map[string]Value, len(ctx.tables))
			per[0] = lower
			rows = append(rows, ctx.newRow(per))
		}
	}

	for i, jn := range x.Joins {
		right := i + 1
		rightRows, err := s.scanTable(right, ctx)
		if err != nil {
			return nil, err
		}
		rightCols, leftKeys, err := ctx.joinConds(jn.On, right)
		if err != nil {
			return nil, err
		}

		method := ctx.chooseJoinMethod(right, rightCols)

		next := make([]*jRow, 0, len(rows))
		if method == "pk" || method == "index" {
			// 索引探测连接：左表每一行拿连接键直接去右表取，右表不建哈希也不全表扫。
			// 同一个键在左表重复出现时复用探测结果，避免对索引重复打点。
			cache := make(map[string][]map[string]Value, len(rows))
			probe := func(kv Value) ([]map[string]Value, error) {
				if kv.IsNull() {
					return nil, nil
				}
				ck := string(kv.JSON())
				if hit, ok := cache[ck]; ok {
					return hit, nil
				}
				var got []Row
				var err error
				if method == "pk" {
					r, gerr := s.get(ctx.tables[right].name, kv.Text())
					if errors.Is(gerr, ErrNotFound) {
						cache[ck] = nil
						return nil, nil
					}
					if gerr != nil {
						return nil, gerr
					}
					got = []Row{r}
				} else {
					got, err = s.scanByField(ctx.tables[right].name, rightCols[0], kv)
					if err != nil {
						return nil, err
					}
				}
				out := make([]map[string]Value, 0, len(got))
				for _, r := range got {
					vals := ctx.tables[right].sc.typedVals(r.Doc)
					lower := make(map[string]Value, len(vals)+1)
					for k, v := range vals {
						lower[strings.ToLower(k)] = v
					}
					if _, ok := lower["id"]; !ok {
						lower["id"] = TextVal(r.ID)
					}
					// 二级索引是前缀语义，等值语义要自己再比一次
					if eq, known, eerr := evalBool(&BinaryExpr{Op: "=", L: &ColExpr{Name: rightCols[0]}, R: &LitExpr{V: kv}}, lower, nil); eerr != nil || !known || !eq {
						continue
					}
					out = append(out, lower)
				}
				cache[ck] = out
				return out, nil
			}
			for _, lr := range rows {
				hits, err := probe(lr.m[leftKeys[0]])
				if err != nil {
					return nil, err
				}
				if len(hits) == 0 && jn.Left {
					per := make([]map[string]Value, len(ctx.tables))
					copy(per, lr.per)
					per[right] = nullRow(ctx.tables[right].cols)
					next = append(next, ctx.newRow(per))
					continue
				}
				for _, rr := range hits {
					per := make([]map[string]Value, len(ctx.tables))
					copy(per, lr.per)
					per[right] = rr
					next = append(next, ctx.newRow(per))
				}
			}
		} else {
			// 右侧建哈希表：键 = 连接列的值
			buckets := make(map[string][]map[string]Value, len(rightRows))
			for _, rr := range rightRows {
				var b strings.Builder
				null := false
				for _, col := range rightCols {
					v, ok := rr[strings.ToLower(col)]
					if !ok || v.IsNull() {
						null = true
						break
					}
					b.Write(v.JSON())
					b.WriteByte(0x1f)
				}
				if null {
					continue // NULL 不参与等值匹配，符合 SQL 语义
				}
				k := b.String()
				buckets[k] = append(buckets[k], rr)
			}

			next = make([]*jRow, 0, len(rows))
			for _, lr := range rows {
				var b strings.Builder
				null := false
				for _, k := range leftKeys {
					v, ok := lr.m[k]
					if !ok || v.IsNull() {
						null = true
						break
					}
					b.Write(v.JSON())
					b.WriteByte(0x1f)
				}
				matched := false
				if !null {
					for _, rr := range buckets[b.String()] {
						per := make([]map[string]Value, len(ctx.tables))
						copy(per, lr.per)
						per[right] = rr
						next = append(next, ctx.newRow(per))
						matched = true
					}
				}
				if !matched && jn.Left {
					per := make([]map[string]Value, len(ctx.tables))
					copy(per, lr.per)
					per[right] = nullRow(ctx.tables[right].cols)
					next = append(next, ctx.newRow(per))
				}
			}
		}
		// 这一阶段能求值的谓词立刻过滤，减少后续行数
		var keep []Expr
		for j, c := range conjuncts {
			if stages[j] == right {
				keep = append(keep, c)
			}
		}
		if len(keep) > 0 {
			filtered := next[:0]
			for _, r := range next {
				ok := true
				for _, c := range keep {
					t, known, err := evalBool(c, r.m, args)
					if err != nil {
						return nil, err
					}
					if !known || !t {
						ok = false
						break
					}
				}
				if ok {
					filtered = append(filtered, r)
				}
			}
			next = filtered
		}
		rows = next
	}
	return rows, nil
}

// outCol 是投影里的一列：要么是某张表的某一列（SELECT * 展开），要么是一个表达式。
type outCol struct {
	name  string
	star  bool
	tab   int
	col   string
	expr  Expr
	alias string
}

func (c *joinCtx) buildOutCols(x *SelectStmt) ([]outCol, error) {
	var out []outCol
	for _, it := range x.Items {
		if it.Star {
			for i, t := range c.tables {
				for _, col := range t.cols {
					out = append(out, outCol{name: col, star: true, tab: i, col: col})
				}
			}
			continue
		}
		for _, col := range walkCols(it.Expr) {
			if strings.HasPrefix(col.Name, "__win") {
				continue // 窗口函数的隐藏列，不是表中的列
			}
			if _, _, err := c.resolve(col); err != nil {
				return nil, err
			}
		}
		name := "?column?"
		if it.Alias != "" {
			name = it.Alias
		} else if ce, ok := it.Expr.(*ColExpr); ok {
			name = ce.Name
		} else if fe, ok := it.Expr.(*FuncExpr); ok {
			name = fe.Name
		}
		out = append(out, outCol{name: name, expr: it.Expr, alias: it.Alias})
	}
	return out, nil
}

func (c *joinCtx) projectRow(r *jRow, cols []outCol, args []Value) ([]Value, error) {
	out := make([]Value, 0, len(cols))
	for _, oc := range cols {
		if oc.star {
			out = append(out, r.value(oc.tab, oc.col))
			continue
		}
		v, err := eval(oc.expr, r.m, args)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// orderSpec 描述一个排序键的来源：优先用投影后的列（别名/列名），否则回落到合并视图。
type orderSpec struct {
	outIdx int    // >=0 表示投影列下标
	mkey   string // 否则按合并视图的键取值
	desc   bool
}

func (s *Session) selectJoin(x *SelectStmt, args []Value) (*Result, error) {
	ctx, err := s.loadJoinCtx(x, args)
	if err != nil {
		return nil, err
	}
	cols, err := ctx.buildOutCols(x)
	if err != nil {
		return nil, err
	}
	for _, g := range x.GroupBy {
		if err := ctx.checkName(g); err != nil {
			return nil, err
		}
	}
	rows, err := s.joinRows(ctx, x, args)
	if err != nil {
		return nil, err
	}

	needAll := len(x.GroupBy) > 0 || hasAggInList(x.Items) || x.Distinct
	if wins := windowInList(x.Items); len(wins) > 0 {
		if needAll {
			return nil, fmt.Errorf("sql: window functions cannot be combined with GROUP BY or aggregate functions")
		}
		maps := make([]map[string]Value, len(rows))
		for i, r := range rows {
			maps[i] = r.m
		}
		wv, err := computeWindows(maps, wins, args)
		if err != nil {
			return nil, err
		}
		for i, r := range rows {
			for j := range wins {
				r.m[winKey(j)] = wv[i][j]
			}
		}
		x = &SelectStmt{
			Distinct: x.Distinct, Items: replaceWindows(x.Items, wins),
			Table: x.Table, Alias: x.Alias, FromSub: x.FromSub, Joins: x.Joins,
			Where: x.Where, GroupBy: x.GroupBy, OrderBy: x.OrderBy,
			Limit: x.Limit, Offset: x.Offset,
		}
		cols, err = ctx.buildOutCols(x)
		if err != nil {
			return nil, err
		}
	}
	if needAll && len(windowInList(x.Items)) == 0 {
		return ctx.aggregate(x, rows, cols, args)
	}

	// 普通投影 + 排序
	type pair struct {
		vals []Value
		row  *jRow
	}
	pairs := make([]pair, 0, len(rows))
	for _, r := range rows {
		v, err := ctx.projectRow(r, cols, args)
		if err != nil {
			return nil, err
		}
		pairs = append(pairs, pair{vals: v, row: r})
	}

	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.name
	}

	if len(x.OrderBy) > 0 {
		specs := make([]orderSpec, len(x.OrderBy))
		for i, o := range x.OrderBy {
			sp := orderSpec{outIdx: -1, desc: o.Desc}
			for ci, n := range names {
				if strings.EqualFold(n, o.Col) {
					sp.outIdx = ci
					break
				}
			}
			if sp.outIdx < 0 {
				// 没投影出来：允许按未选出的列排序（SQL 允许），转成合并视图的键
				col, err := ctx.colFromName(o.Col)
				if err != nil {
					return nil, err
				}
				sp.mkey = ctx.mkey(col.tab, col.col)
			}
			specs[i] = sp
		}
		sort.SliceStable(pairs, func(a, b int) bool {
			for _, sp := range specs {
				var av, bv Value
				if sp.outIdx >= 0 {
					av, bv = pairs[a].vals[sp.outIdx], pairs[b].vals[sp.outIdx]
				} else {
					av, bv = pairs[a].row.m[sp.mkey], pairs[b].row.m[sp.mkey]
				}
				if av.IsNull() != bv.IsNull() {
					return bv.IsNull()
				}
				if av.IsNull() {
					continue
				}
				cmp, inc := cmpValues(av, bv)
				if inc || cmp == 0 {
					continue
				}
				if sp.desc {
					return cmp > 0
				}
				return cmp < 0
			}
			return false
		})
	}

	res := &Result{Columns: names}
	for _, p := range pairs {
		res.Rows = append(res.Rows, p.vals)
	}
	if x.Distinct {
		res.Rows = dedupeRows(res.Rows)
	}
	if x.Offset > 0 && x.Offset < len(res.Rows) {
		res.Rows = res.Rows[x.Offset:]
	} else if x.Offset >= len(res.Rows) {
		res.Rows = nil
	}
	if x.Limit >= 0 && x.Limit < len(res.Rows) {
		res.Rows = res.Rows[:x.Limit]
	}
	res.Tag = fmt.Sprintf("SELECT %d", len(res.Rows))
	res.Affected = int64(len(res.Rows))
	return res, nil
}

type colRef struct {
	tab int
	col string
}

// colFromName 把 "t.col" / "col" 解析成 (表, 列)。
func (c *joinCtx) colFromName(name string) (colRef, error) {
	if i := strings.LastIndex(name, "."); i >= 0 {
		ce := &ColExpr{Qual: name[:i], Name: name[i+1:]}
		t, col, err := c.resolve(ce)
		if err != nil {
			return colRef{}, err
		}
		return colRef{tab: t, col: col}, nil
	}
	t, col, err := c.resolve(&ColExpr{Name: name})
	if err != nil {
		return colRef{}, err
	}
	return colRef{tab: t, col: col}, nil
}

func (c *joinCtx) checkName(name string) error {
	_, err := c.colFromName(name)
	return err
}

// aggregate 在连接结果上做 GROUP BY / 聚合。
func (c *joinCtx) aggregate(x *SelectStmt, rows []*jRow, cols []outCol, args []Value) (*Result, error) {
	names := make([]string, len(cols))
	for i, oc := range cols {
		names[i] = oc.name
	}
	res := &Result{Columns: names}

	groupKeys := make([]string, len(x.GroupBy))
	for i, g := range x.GroupBy {
		ref, err := c.colFromName(g)
		if err != nil {
			return nil, err
		}
		groupKeys[i] = c.mkey(ref.tab, ref.col)
	}

	type group struct {
		rows []*jRow
	}
	var order []*group
	index := map[string]*group{}
	if len(groupKeys) == 0 {
		if len(rows) > 0 {
			order = []*group{{rows: rows}}
		} else {
			// 无 GROUP BY 的聚合在空集上也应返回一行（COUNT=0）
			order = []*group{{}}
		}
	} else {
		for _, r := range rows {
			var b strings.Builder
			for _, k := range groupKeys {
				b.Write(r.m[k].JSON())
				b.WriteByte(0x1f)
			}
			key := b.String()
			g, ok := index[key]
			if !ok {
				g = &group{}
				index[key] = g
				order = append(order, g)
			}
			g.rows = append(g.rows, r)
		}
	}

	for _, g := range order {
		if x.Having != nil {
			var sample *jRow
			if len(g.rows) > 0 {
				sample = g.rows[0]
			}
			ok, err := evalHavingJoin(x.Having, g.rows, sample, args)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		var first *jRow
		if len(g.rows) > 0 {
			first = g.rows[0]
		}
		out := make([]Value, 0, len(cols))
		for _, oc := range cols {
			switch {
			case oc.star:
				if first == nil {
					out = append(out, NullVal())
				} else {
					out = append(out, first.value(oc.tab, oc.col))
				}
			case HasAgg(oc.expr):
				v, err := evalAggJoin(oc.expr, g.rows, args)
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			default:
				// 非聚合列必须出现在 GROUP BY 里
				if len(groupKeys) > 0 {
					for _, col := range walkCols(oc.expr) {
						t, colName, err := c.resolve(col)
						if err != nil {
							return nil, err
						}
						if !containsFold(x.GroupBy, c.mkey(t, colName)) &&
							!containsFold(x.GroupBy, colName) &&
							!containsFold(x.GroupBy, c.tables[t].key+"."+colName) {
							return nil, fmt.Errorf("sql: column %q must appear in GROUP BY or be used in an aggregate", col.Name)
						}
					}
				}
				var m map[string]Value
				if first != nil {
					m = first.m
				}
				v, err := eval(oc.expr, m, args)
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			}
		}
		res.Rows = append(res.Rows, out)
	}

	if len(x.OrderBy) > 0 {
		idx := make([]int, len(x.OrderBy))
		for i, o := range x.OrderBy {
			idx[i] = -1
			for ci, n := range names {
				if strings.EqualFold(n, o.Col) {
					idx[i] = ci
					break
				}
			}
			if idx[i] < 0 {
				return nil, fmt.Errorf("sql: ORDER BY %q must match a selected column when using GROUP BY", o.Col)
			}
		}
		sortValueRows(res.Rows, idx, x.OrderBy)
	}
	if x.Distinct {
		res.Rows = dedupeRows(res.Rows)
	}
	if x.Offset > 0 && x.Offset < len(res.Rows) {
		res.Rows = res.Rows[x.Offset:]
	} else if x.Offset >= len(res.Rows) {
		res.Rows = nil
	}
	if x.Limit >= 0 && x.Limit < len(res.Rows) {
		res.Rows = res.Rows[:x.Limit]
	}
	res.Tag = fmt.Sprintf("SELECT %d", len(res.Rows))
	res.Affected = int64(len(res.Rows))
	return res, nil
}

// evalAggJoin 在连接行集合上计算聚合，NULL 处理遵循 SQL 标准。
func evalAggJoin(e Expr, rows []*jRow, args []Value) (Value, error) {
	switch x := e.(type) {
	case *FuncExpr:
		switch x.Name {
		case "count":
			if x.Star {
				return IntVal(int64(len(rows))), nil
			}
			var n int64
			for _, r := range rows {
				v, err := eval(x.Arg, r.m, args)
				if err != nil {
					return NullVal(), err
				}
				if !v.IsNull() {
					n++
				}
			}
			return IntVal(n), nil
		case "sum", "avg":
			var sum float64
			var decSum int64
			var n int64
			isInt, isDec := true, true
			for _, r := range rows {
				v, err := eval(x.Arg, r.m, args)
				if err != nil {
					return NullVal(), err
				}
				if v.IsNull() {
					continue
				}
				f, ok := v.AsFloat()
				if !ok {
					return NullVal(), fmt.Errorf("sql: %s() needs numeric values", x.Name)
				}
				if v.K != KInt {
					isInt = false
				}
				if v.K != KFloat {
					if d, ok := decOf(v); ok {
						decSum += d
					} else {
						isDec = false
					}
				} else {
					isDec = false
				}
				sum += f
				n++
			}
			if n == 0 {
				return NullVal(), nil
			}
			if isDec && !isInt {
				if x.Name == "avg" {
					return DecVal(roundDiv(decSum, n)), nil
				}
				return DecVal(decSum), nil
			}
			if x.Name == "avg" {
				return FloatVal(sum / float64(n)), nil
			}
			if isInt {
				return IntVal(int64(sum)), nil
			}
			return FloatVal(sum), nil
		case "min", "max":
			var best Value
			found := false
			for _, r := range rows {
				v, err := eval(x.Arg, r.m, args)
				if err != nil {
					return NullVal(), err
				}
				if v.IsNull() {
					continue
				}
				if !found {
					best, found = v, true
					continue
				}
				cmp, inc := cmpValues(v, best)
				if inc {
					continue
				}
				if x.Name == "min" && cmp < 0 || x.Name == "max" && cmp > 0 {
					best = v
				}
			}
			if !found {
				return NullVal(), nil
			}
			return best, nil
		}
		return NullVal(), fmt.Errorf("sql: aggregate %s() is not allowed here", x.Name)
	case *UnaryExpr:
		v, err := evalAggJoin(x.X, rows, args)
		if err != nil {
			return NullVal(), err
		}
		if x.Op == "not" {
			if v.IsNull() {
				return NullVal(), nil
			}
			return BoolVal(!v.B), nil
		}
		return eval(&UnaryExpr{Op: x.Op, X: &LitExpr{V: v}}, nil, args)
	case *BinaryExpr:
		l, err := evalAggJoin(x.L, rows, args)
		if err != nil {
			return NullVal(), err
		}
		r, err := evalAggJoin(x.R, rows, args)
		if err != nil {
			return NullVal(), err
		}
		return eval(&BinaryExpr{Op: x.Op, L: &LitExpr{V: l}, R: &LitExpr{V: r}}, nil, args)
	}
	if HasAgg(e) {
		return NullVal(), fmt.Errorf("sql: unsupported aggregate expression")
	}
	return NullVal(), fmt.Errorf("sql: expression is not grouped")
}

// evalHavingValue 在连接后的分组里求值（HAVING）：聚合按组算，普通列取组内首行。
func evalHavingValue(e Expr, rows []*jRow, sample *jRow, args []Value) (Value, error) {
	row := map[string]Value{}
	if sample != nil {
		row = sample.m
	}
	switch x := e.(type) {
	case *FuncExpr:
		if !x.Scalar {
			return evalAggJoin(x, rows, args)
		}
		return evalScalar(x.Name, x.Arg, row, args)
	case *UnaryExpr:
		if x.Op == "not" {
			v, err := evalHavingValue(x.X, rows, sample, args)
			if err != nil {
				return NullVal(), err
			}
			t, known := v.Truth()
			if !known {
				return NullVal(), nil
			}
			return BoolVal(!t), nil
		}
		return eval(x, row, args)
	case *BinaryExpr:
		if x.Op == "and" || x.Op == "or" {
			l, err := evalHavingValue(x.L, rows, sample, args)
			if err != nil {
				return NullVal(), err
			}
			r, err := evalHavingValue(x.R, rows, sample, args)
			if err != nil {
				return NullVal(), err
			}
			return eval(&BinaryExpr{Op: x.Op, L: &LitExpr{V: l}, R: &LitExpr{V: r}}, nil, nil)
		}
		l, err := evalHavingValue(x.L, rows, sample, args)
		if err != nil {
			return NullVal(), err
		}
		r, err := evalHavingValue(x.R, rows, sample, args)
		if err != nil {
			return NullVal(), err
		}
		return eval(&BinaryExpr{Op: x.Op, L: &LitExpr{V: l}, R: &LitExpr{V: r}}, nil, nil)
	case *InExpr:
		l, err := evalHavingValue(x.X, rows, sample, args)
		if err != nil {
			return NullVal(), err
		}
		list := make([]Expr, 0, len(x.List))
		for _, it := range x.List {
			v, err := evalHavingValue(it, rows, sample, args)
			if err != nil {
				return NullVal(), err
			}
			list = append(list, &LitExpr{V: v})
		}
		return eval(&InExpr{X: &LitExpr{V: l}, List: list, Not: x.Not}, nil, nil)
	case *BetweenExpr:
		v, err := evalHavingValue(x.X, rows, sample, args)
		if err != nil {
			return NullVal(), err
		}
		lo, err := evalHavingValue(x.Lo, rows, sample, args)
		if err != nil {
			return NullVal(), err
		}
		hi, err := evalHavingValue(x.Hi, rows, sample, args)
		if err != nil {
			return NullVal(), err
		}
		return eval(&BetweenExpr{X: &LitExpr{V: v}, Lo: &LitExpr{V: lo}, Hi: &LitExpr{V: hi}, Not: x.Not}, nil, nil)
	case *IsNullExpr:
		v, err := evalHavingValue(x.X, rows, sample, args)
		if err != nil {
			return NullVal(), err
		}
		return eval(&IsNullExpr{X: &LitExpr{V: v}, Not: x.Not}, nil, nil)
	}
	return eval(e, row, args)
}

// evalHavingJoin 按三值逻辑给出 HAVING 的布尔结论（UNKNOWN 视为不通过）。
func evalHavingJoin(e Expr, rows []*jRow, sample *jRow, args []Value) (bool, error) {
	v, err := evalHavingValue(e, rows, sample, args)
	if err != nil {
		return false, err
	}
	t, known := v.Truth()
	return known && t, nil
}
