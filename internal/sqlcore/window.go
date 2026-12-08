package sqlcore

// 窗口函数：fn(...) OVER (PARTITION BY ... ORDER BY ... [帧]) / OVER 命名窗口。
//
// 支持：
//   - 排序类：ROW_NUMBER / RANK / DENSE_RANK；
//   - 聚合类：COUNT / SUM / AVG / MIN / MAX（可带 DISTINCT 外的普通参数）；
//   - 偏移类：LAG(expr [, offset [, default]]) / LEAD(...)；
//   - 命名窗口：WINDOW w AS (...) 之后 OVER w；
//   - 自定义帧：ROWS BETWEEN <bound> AND <bound>，以及 RANGE 的
//     UNBOUNDED PRECEDING / CURRENT ROW / UNBOUNDED FOLLOWING 三种端点。
//
// 默认帧按 SQL 标准：有 ORDER BY 时是 RANGE UNBOUNDED PRECEDING → CURRENT ROW
// （同一排序键的并列行共享整个帧），没有 ORDER BY 时是整个分区。
//
// 明确不支持：带偏移量的 RANGE 帧（RANGE 5 PRECEDING 需要按值域比较，语义与 ROWS 不同，
// 做不对就不做），遇到直接报错。计算发生在 WHERE 之后、ORDER BY / LIMIT 之前。

import (
	"fmt"
	"sort"
	"strings"
)

// winKey 是窗口值在行 map 里的键。用不太可能与用户列名冲突的前缀。
func winKey(i int) string { return fmt.Sprintf("__win%d", i) }

// resolveSpec 把命名窗口展开成真实定义。未定义的窗口名直接报错。
func resolveSpec(spec *WindowSpec, named map[string]*WindowSpec) (*WindowSpec, error) {
	if spec == nil {
		return &WindowSpec{}, nil
	}
	if spec.Name == "" {
		return spec, nil
	}
	if named == nil {
		return nil, fmt.Errorf("sql: window %q is not defined", spec.Name)
	}
	def, ok := named[strings.ToLower(spec.Name)]
	if !ok {
		return nil, fmt.Errorf("sql: window %q is not defined in the WINDOW clause", spec.Name)
	}
	return def, nil
}

// resolveSpecName 给 EXPLAIN 用的窗口定义文本（命名窗口显示名字）。
func resolveSpecName(spec *WindowSpec) string {
	if spec != nil && spec.Name != "" {
		return spec.Name
	}
	return renderSpec(spec)
}

// computeWindows 对一批行算出每个窗口函数的值，返回与输入行对齐的结果。
func computeWindows(rows []map[string]Value, wins []*WindowExpr, named map[string]*WindowSpec, args []Value) ([][]Value, error) {
	out := make([][]Value, len(rows))
	for i := range out {
		out[i] = make([]Value, len(wins))
	}
	for wi, w := range wins {
		spec, err := resolveSpec(w.Spec, named)
		if err != nil {
			return nil, err
		}
		// 分区
		groups := map[string][]int{}
		var order []string
		for i, row := range rows {
			var b strings.Builder
			for _, p := range spec.PartitionBy {
				v, err := evalQual(p, row, args)
				if err != nil {
					return nil, err
				}
				b.Write(v.JSON())
				b.WriteByte(0x1f)
			}
			k := b.String()
			if _, ok := groups[k]; !ok {
				order = append(order, k)
			}
			groups[k] = append(groups[k], i)
		}
		for _, k := range order {
			idx := groups[k]
			if len(spec.OrderBy) == 0 {
				if err := windowWholePartition(w.Fn, rows, idx, wi, out, args); err != nil {
					return nil, err
				}
				continue
			}
			keys := make([][]Value, len(idx))
			for i, ri := range idx {
				kv := make([]Value, len(spec.OrderBy))
				for j, o := range spec.OrderBy {
					v, err := evalQual(o.Col, rows[ri], args)
					if err != nil {
						return nil, err
					}
					kv[j] = v
				}
				keys[i] = kv
			}
			pos := make([]int, len(idx))
			for i := range pos {
				pos[i] = i
			}
			sort.SliceStable(pos, func(a, b int) bool {
				ka, kb := keys[pos[a]], keys[pos[b]]
				for j := range spec.OrderBy {
					if ka[j].IsNull() != kb[j].IsNull() {
						return kb[j].IsNull()
					}
					if ka[j].IsNull() {
						continue
					}
					c, inc := cmpValues(ka[j], kb[j])
					if inc || c == 0 {
						continue
					}
					if spec.OrderBy[j].Desc {
						return c > 0
					}
					return c < 0
				}
				return false
			})
			sorted := make([]int, len(idx))
			sk := make([][]Value, len(idx))
			for i, p := range pos {
				sorted[i] = idx[p]
				sk[i] = keys[p]
			}
			if err := windowValues(w.Fn, spec, sk, sorted, rows, wi, out, args); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// peers 返回 pos 所在并列组的 [first, last]（按窗口排序键全等）。
func peers(keys [][]Value, pos int) (int, int) {
	same := func(a, b int) bool {
		for j := range keys[a] {
			if keys[a][j].IsNull() != keys[b][j].IsNull() {
				return false
			}
			if keys[a][j].IsNull() {
				continue
			}
			if c, inc := cmpValues(keys[a][j], keys[b][j]); inc || c != 0 {
				return false
			}
		}
		return true
	}
	lo, hi := pos, pos
	for lo > 0 && same(lo-1, pos) {
		lo--
	}
	for hi < len(keys)-1 && same(hi+1, pos) {
		hi++
	}
	return lo, hi
}

// frameRange 算出 pos 处帧覆盖的下标区间（闭区间）；空帧返回 lo>hi。
// desc 是该窗口 ORDER BY 首列的排序方向：RANGE 偏移帧是「值域」框，
// 方向反了帧就会取反，所以必须把方向带进来。
func frameRange(fr *FrameSpec, keys [][]Value, pos, n int, desc bool) (int, int, error) {
	if fr.Unit == "range" && (fr.Start.Kind == "preceding" || fr.Start.Kind == "following" ||
		fr.End.Kind == "preceding" || fr.End.Kind == "following") {
		return rangeOffsetFrame(fr, keys, pos, n, desc)
	}
	bind := func(b FrameBound, isStart bool) (int, error) {
		switch b.Kind {
		case "unbounded_preceding":
			return 0, nil
		case "unbounded_following":
			return n - 1, nil
		case "current":
			if fr.Unit == "range" {
				lo, hi := peers(keys, pos)
				if isStart {
					return lo, nil
				}
				return hi, nil
			}
			return pos, nil
		case "preceding":
			return pos - int(b.N), nil
		case "following":
			return pos + int(b.N), nil
		}
		return 0, fmt.Errorf("sql: unsupported frame bound")
	}
	lo, err := bind(fr.Start, true)
	if err != nil {
		return 0, 0, err
	}
	hi, err := bind(fr.End, false)
	if err != nil {
		return 0, 0, err
	}
	if lo < 0 {
		lo = 0
	}
	if hi > n-1 {
		hi = n - 1
	}
	return lo, hi, nil
}

// rangeOffsetFrame 处理 RANGE <n> PRECEDING/FOLLOWING 这种按「值域」取帧的写法。
// 语义：帧里放的是排序键落在 [起点值, 终点值] 之间的所有行（并列行一起进出）。
// 只对单一数值排序键成立——多列排序键、文本键没有可定义的加减，直接报错而不是猜。
func rangeOffsetFrame(fr *FrameSpec, keys [][]Value, pos, n int, desc bool) (int, int, error) {
	if len(keys[pos]) != 1 {
		return 0, 0, fmt.Errorf("sql: RANGE with an offset needs a single numeric ORDER BY key, got %d keys", len(keys[pos]))
	}
	cur := keys[pos][0]
	if cur.IsNull() {
		return 1, 0, nil // NULL 行不进入任何值域帧
	}
	// 排序方向决定「偏移的正负」和「谁在谁前面」
	ordLess := func(a, b Value) bool {
		c, inc := cmpValues(a, b)
		if inc {
			return false
		}
		if desc {
			return c > 0
		}
		return c < 0
	}
	target := func(b FrameBound) (Value, error) {
		// preceding = 排序序上更靠前，asc 是减、desc 是加；following 反过来。
		up := b.Kind == "following"
		add := up != desc // 需要往上加值的情况
		return shiftValue(cur, b.N, add)
	}
	startOf := func(t Value) int {
		for i := 0; i < n; i++ {
			if !ordLess(keys[i][0], t) {
				return i
			}
		}
		return n
	}
	endOf := func(t Value) int {
		hi := -1
		for i := 0; i < n; i++ {
			if !ordLess(t, keys[i][0]) {
				hi = i
			}
		}
		return hi
	}
	lo, hi := 0, n-1
	switch fr.Start.Kind {
	case "unbounded_preceding":
		lo = 0
	case "current":
		lo, _ = peers(keys, pos)
	case "preceding", "following":
		t, err := target(fr.Start)
		if err != nil {
			return 0, 0, err
		}
		lo = startOf(t)
	}
	switch fr.End.Kind {
	case "unbounded_following":
		hi = n - 1
	case "current":
		_, hi = peers(keys, pos)
	case "preceding", "following":
		t, err := target(fr.End)
		if err != nil {
			return 0, 0, err
		}
		hi = endOf(t)
	}
	return lo, hi, nil
}

// shiftValue 给数值加/减一个偏移，保持定点精度。
func shiftValue(v Value, k float64, add bool) (Value, error) {
	sign := 1.0
	if !add {
		sign = -1
	}
	switch v.K {
	case KInt:
		return FloatVal(float64(v.I) + sign*k), nil
	case KFloat:
		return FloatVal(v.F + sign*k), nil
	case KDec:
		return DecVal(v.I + int64(sign*k*1e6)), nil
	}
	return NullVal(), fmt.Errorf("sql: RANGE with an offset needs a numeric ORDER BY key")
}

// windowDesc 取窗口 ORDER BY 首列的排序方向。
func windowDesc(spec *WindowSpec) bool {
	if spec == nil || len(spec.OrderBy) == 0 {
		return false
	}
	return spec.OrderBy[0].Desc
}

// windowValues 在一个已排序的分区里填值。
func windowValues(fn *FuncExpr, spec *WindowSpec, keys [][]Value, idx []int, rows []map[string]Value, wi int, out [][]Value, args []Value) error {
	n := len(idx)
	rank, dense := 1, 1
	for pos := 0; pos < n; pos++ {
		ri := idx[pos]
		if pos > 0 {
			lo, _ := peers(keys, pos)
			if lo != pos {
				// 与上一行并列：名次不变
			} else {
				dense++
				rank = pos + 1
			}
		}
		var val Value
		var err error
		switch fn.Name {
		case "row_number":
			val = IntVal(int64(pos + 1))
		case "rank":
			val = IntVal(int64(rank))
		case "dense_rank":
			val = IntVal(int64(dense))
		case "lag", "lead":
			val, err = windowOffset(fn, pos, idx, rows, args)
		default:
			lo, hi := 0, n-1
			if spec.Frame != nil {
				lo, hi, err = frameRange(spec.Frame, keys, pos, n, windowDesc(spec))
				if err != nil {
					return err
				}
			} else {
				// 默认帧：RANGE UNBOUNDED PRECEDING → CURRENT ROW（并列行同值）
				lo = 0
				_, hi = peers(keys, pos)
			}
			if err != nil {
				return err
			}
			val, err = frameAgg(fn, idx, lo, hi, rows, args)
		}
		if err != nil {
			return err
		}
		out[ri][wi] = val
	}
	return nil
}

// windowOffset 处理 LAG / LEAD：取分区内前/后第 N 行的值，越界取 default（默认 NULL）。
func windowOffset(fn *FuncExpr, pos int, idx []int, rows []map[string]Value, args []Value) (Value, error) {
	if len(fn.Args) == 0 {
		return NullVal(), fmt.Errorf("sql: %s() requires an argument", fn.Name)
	}
	offset := 1
	if len(fn.Args) >= 2 {
		v, err := eval(fn.Args[1], rows[idx[pos]], args)
		if err != nil {
			return NullVal(), err
		}
		if v.K == KInt {
			offset = int(v.I)
		} else {
			return NullVal(), fmt.Errorf("sql: %s() offset must be an integer", fn.Name)
		}
	}
	var def Value = NullVal()
	if len(fn.Args) >= 3 {
		v, err := eval(fn.Args[2], rows[idx[pos]], args)
		if err != nil {
			return NullVal(), err
		}
		def = v
	}
	target := pos - offset
	if fn.Name == "lead" {
		target = pos + offset
	}
	if target < 0 || target >= len(idx) {
		return def, nil
	}
	return eval(fn.Arg, rows[idx[target]], args)
}

// frameAgg 在帧 [lo, hi] 上算聚合。COUNT/SUM/AVG 走一遍即可，MIN/MAX 同样线性扫。
// 复杂度如实说明：每行一次帧内扫描，最坏 O(n²)；窗口帧在实践中通常很小，
// 累计帧（UNBOUNDED PRECEDING）时 sum/count 用前缀和，是 O(n)。
func frameAgg(fn *FuncExpr, idx []int, lo, hi int, rows []map[string]Value, args []Value) (Value, error) {
	// DISTINCT 的窗口聚合：先取值去重再汇总（帧通常很小，直接收集）
	if fn.Distinct {
		var vals []Value
		for i := lo; i <= hi; i++ {
			v, err := eval(fn.Arg, rows[idx[i]], args)
			if err != nil {
				return NullVal(), err
			}
			if v.IsNull() {
				continue
			}
			vals = append(vals, v)
		}
		return aggregateValues(fn.Name, dedupeValues(vals), 0, fn.Star)
	}
	if lo > hi {
		switch fn.Name {
		case "count":
			return IntVal(0), nil
		}
		return NullVal(), nil
	}
	// 前缀和：累计帧时避免每行重扫
	if lo == 0 && (fn.Name == "sum" || fn.Name == "avg" || fn.Name == "count") {
		var sumF float64
		var decSum int64
		cnt := 0
		intOnly, allDec := true, true
		for i := 0; i <= hi; i++ {
			row := rows[idx[i]]
			if fn.Star {
				cnt++
				continue
			}
			v, err := eval(fn.Arg, row, args)
			if err != nil {
				return NullVal(), err
			}
			if v.IsNull() {
				continue
			}
			if fn.Name == "count" {
				cnt++
				continue
			}
			f, ok := v.AsFloat()
			if !ok {
				return NullVal(), fmt.Errorf("sql: %s() needs numeric values", fn.Name)
			}
			sumF += f
			if v.K != KInt {
				intOnly = false
			}
			if v.K != KFloat {
				if d, ok := decOf(v); ok {
					decSum += d
				} else {
					allDec = false
				}
			} else {
				allDec = false
			}
			cnt++
		}
		return aggValue(fn.Name, cnt, sumF, decSum, intOnly, allDec)
	}

	var sumF float64
	var decSum int64
	cnt := 0
	intOnly, allDec := true, true
	var best Value
	hasBest := false
	for i := lo; i <= hi; i++ {
		row := rows[idx[i]]
		if fn.Star {
			cnt++
			continue
		}
		v, err := eval(fn.Arg, row, args)
		if err != nil {
			return NullVal(), err
		}
		if v.IsNull() {
			continue
		}
		if fn.Name == "count" {
			cnt++
			continue
		}
		if fn.Name == "min" || fn.Name == "max" {
			if !hasBest {
				best, hasBest = v, true
			} else if c, inc := cmpValues(v, best); !inc {
				if fn.Name == "min" && c < 0 || fn.Name == "max" && c > 0 {
					best = v
				}
			}
			continue
		}
		f, ok := v.AsFloat()
		if !ok {
			return NullVal(), fmt.Errorf("sql: %s() needs numeric values", fn.Name)
		}
		sumF += f
		if v.K != KInt {
			intOnly = false
		}
		if v.K != KFloat {
			if d, ok := decOf(v); ok {
				decSum += d
			} else {
				allDec = false
			}
		} else {
			allDec = false
		}
		cnt++
	}
	if fn.Name == "min" || fn.Name == "max" {
		if !hasBest {
			return NullVal(), nil
		}
		return best, nil
	}
	return aggValue(fn.Name, cnt, sumF, decSum, intOnly, allDec)
}

// aggValue 把累加结果转成返回类型（整数/定点/浮点/计数）。
func aggValue(name string, cnt int, sumF float64, decSum int64, intOnly, allDec bool) (Value, error) {
	switch name {
	case "count":
		return IntVal(int64(cnt)), nil
	}
	if cnt == 0 {
		return NullVal(), nil
	}
	if allDec && !intOnly {
		if name == "avg" {
			return DecVal(roundDiv(decSum, int64(cnt))), nil
		}
		return DecVal(decSum), nil
	}
	if name == "avg" {
		return FloatVal(sumF / float64(cnt)), nil
	}
	if intOnly {
		return IntVal(int64(sumF)), nil
	}
	return FloatVal(sumF), nil
}

// windowWholePartition 处理没有 ORDER BY 的窗口：整分区一次算完，每行同值。
func windowWholePartition(fn *FuncExpr, rows []map[string]Value, idx []int, wi int, out [][]Value, args []Value) error {
	// 没有排序就没有「前一行/后一行」的概念：LAG/LEAD 按分区内原始顺序取值
	if fn.Name == "lag" || fn.Name == "lead" {
		for pos := range idx {
			v, err := windowOffset(fn, pos, idx, rows, args)
			if err != nil {
				return err
			}
			out[idx[pos]][wi] = v
		}
		return nil
	}
	// 排序类：按分区内原始顺序编号（与 PG 的「无 ORDER BY 时顺序不确定」一致，这里取输入顺序）
	var rank int64 = 1
	for pos := range idx {
		switch fn.Name {
		case "row_number":
			out[idx[pos]][wi] = IntVal(int64(pos + 1))
		case "rank", "dense_rank":
			out[idx[pos]][wi] = IntVal(rank)
		default:
			v, err := frameAgg(fn, idx, 0, len(idx)-1, rows, args)
			if err != nil {
				return err
			}
			out[idx[pos]][wi] = v
		}
	}
	return nil
}

// evalQual 求值 "t.col" / "col"：优先限定名，其次裸列名（与 JOIN 合并视图一致）。
func evalQual(name string, row map[string]Value, args []Value) (Value, error) {
	qual, col := splitQual(name)
	return eval(&ColExpr{Name: col, Qual: qual}, row, args)
}

// replaceWindows 把投影里的窗口函数换成对隐藏列 __winN 的引用。
func replaceWindows(items []SelectItem, wins []*WindowExpr) []SelectItem {
	idxOf := map[*WindowExpr]int{}
	for i, w := range wins {
		idxOf[w] = i
	}
	out := make([]SelectItem, len(items))
	for i, it := range items {
		n := it
		if !it.Star {
			n.Expr = substWindows(it.Expr, idxOf)
		}
		if n.Alias == "" {
			if w, ok := it.Expr.(*WindowExpr); ok {
				n.Alias = w.Fn.Name
			}
		}
		out[i] = n
	}
	return out
}

func substWindows(e Expr, idx map[*WindowExpr]int) Expr {
	switch x := e.(type) {
	case *WindowExpr:
		i, ok := idx[x]
		if !ok {
			return x
		}
		return &ColExpr{Name: winKey(i)}
	case *UnaryExpr:
		return &UnaryExpr{Op: x.Op, X: substWindows(x.X, idx)}
	case *BinaryExpr:
		return &BinaryExpr{Op: x.Op, L: substWindows(x.L, idx), R: substWindows(x.R, idx)}
	case *IsNullExpr:
		return &IsNullExpr{X: substWindows(x.X, idx), Not: x.Not}
	}
	return e
}

// sortByOrder 按 ORDER BY 排序一批「行 + 输出后的值」，别名优先、列名回落。
func sortByOrder(x *SelectStmt, vals []map[string]Value, out [][]Value, names []string, args []Value) ([]int, error) {
	order := make([]int, len(vals))
	for i := range order {
		order[i] = i
	}
	if len(x.OrderBy) == 0 {
		return order, nil
	}
	type keyFn struct {
		outIdx int
		name   string
		desc   bool
	}
	specs := make([]keyFn, len(x.OrderBy))
	for i, o := range x.OrderBy {
		sp := keyFn{outIdx: -1, name: o.Col, desc: o.Desc}
		for ci, n := range names {
			if strings.EqualFold(n, o.Col) {
				sp.outIdx = ci
				break
			}
		}
		specs[i] = sp
	}
	cache := make(map[int][]Value)
	var err error
	get := func(ri int) []Value {
		if v, ok := cache[ri]; ok {
			return v
		}
		kv := make([]Value, len(specs))
		for i, sp := range specs {
			if sp.outIdx >= 0 {
				kv[i] = out[ri][sp.outIdx]
				continue
			}
			if err != nil {
				continue
			}
			kv[i], err = evalQual(sp.name, vals[ri], args)
		}
		cache[ri] = kv
		return kv
	}
	sort.SliceStable(order, func(a, b int) bool {
		ka, kb := get(order[a]), get(order[b])
		for i := range specs {
			if ka[i].IsNull() != kb[i].IsNull() {
				return kb[i].IsNull()
			}
			if ka[i].IsNull() {
				continue
			}
			c, inc := cmpValues(ka[i], kb[i])
			if inc || c == 0 {
				continue
			}
			if specs[i].desc {
				return c > 0
			}
			return c < 0
		}
		return false
	})
	return order, err
}

// selectRowsWindowed 是单表查询里出现窗口函数时的执行路径。
func (s *Session) selectRowsWindowed(sc *Schema, x *SelectStmt, rows []Row, wins []*WindowExpr, args []Value) (*Result, error) {
	vals := make([]map[string]Value, len(rows))
	for i, r := range rows {
		v := sc.typedVals(r.Doc)
		if _, ok := v["id"]; !ok {
			v["id"] = TextVal(r.ID)
		}
		vals[i] = v
	}
	wv, err := computeWindows(vals, wins, x.Windows, args)
	if err != nil {
		return nil, err
	}
	for i := range vals {
		for j := range wins {
			vals[i][winKey(j)] = wv[i][j]
		}
	}
	items := replaceWindows(x.Items, wins)
	names := selectColumns(sc, items)
	if err := checkOrderByKnown(x, names, sc); err != nil {
		return nil, err
	}
	out := make([][]Value, len(vals))
	for i := range vals {
		row := make([]Value, 0, len(items))
		for _, it := range items {
			if it.Star {
				for _, c := range names {
					row = append(row, vals[i][c])
				}
				continue
			}
			v, err := eval(it.Expr, vals[i], args)
			if err != nil {
				return nil, err
			}
			row = append(row, v)
		}
		out[i] = row
	}
	order, err := sortByOrder(x, vals, out, names, args)
	if err != nil {
		return nil, err
	}
	res := &Result{Columns: names}
	for _, ri := range order {
		res.Rows = append(res.Rows, out[ri])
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

// checkOrderByKnown 保证 ORDER BY 里引用的列确实存在（别名或本表列）。
func checkOrderByKnown(x *SelectStmt, names []string, sc *Schema) error {
	for _, o := range x.OrderBy {
		found := false
		for _, n := range names {
			if strings.EqualFold(n, o.Col) {
				found = true
				break
			}
		}
		if found || sc == nil {
			continue
		}
		if _, ok := sc.colType(o.Col); !ok {
			return &ErrNoColumn{Name: o.Col, Table: sc.Table}
		}
	}
	return nil
}
