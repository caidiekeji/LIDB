package sqlcore

// 窗口函数：fn(...) OVER (PARTITION BY a, b ORDER BY c [DESC])。
//
// 语义按 SQL 标准的最小可用集实现：
//   - 分区内按 ORDER BY 排序，ROW_NUMBER / RANK / DENSE_RANK 编号；
//   - 聚合类（SUM/COUNT/AVG/MIN/MAX）无 ORDER BY 时统计整个分区，
//     有 ORDER BY 时按「起点到当前行」的累计帧（默认帧）；
//   - 计算发生在 WHERE 之后、ORDER BY / LIMIT 之前，作用在整个结果集上。
//
// 明确不做：命名窗口（WINDOW w AS）、多 frame 定义（ROWS BETWEEN ...）、
// LAG/LEAD/NTILE 等；这些直接报错，不静默返回近似结果。

import (
	"fmt"
	"sort"
	"strings"
)

// winKey 是窗口值在行 map 里的键。用不太可能与用户列名冲突的前缀。
func winKey(i int) string { return fmt.Sprintf("__win%d", i) }

// computeWindows 对一批行算出每个窗口函数的值，返回与输入行对齐的结果。
func computeWindows(rows []map[string]Value, wins []*WindowExpr, args []Value) ([][]Value, error) {
	out := make([][]Value, len(rows))
	for i := range out {
		out[i] = make([]Value, len(wins))
	}
	for wi, w := range wins {
		// 分区
		groups := map[string][]int{}
		var order []string
		for i, row := range rows {
			var b strings.Builder
			for _, p := range w.Spec.PartitionBy {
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
			// 分区内排序
			if len(w.Spec.OrderBy) > 0 {
				keys := make([][]Value, len(idx))
				for i, ri := range idx {
					kv := make([]Value, len(w.Spec.OrderBy))
					for j, o := range w.Spec.OrderBy {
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
					for j := range w.Spec.OrderBy {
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
						if w.Spec.OrderBy[j].Desc {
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
				idx, keys = sorted, sk
				if err := windowValues(w, rows, idx, keys, wi, out, args); err != nil {
					return nil, err
				}
				continue
			}
			if err := windowWholePartition(w, rows, idx, wi, out, args); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// windowValues 在一个分区内填值。keys 非空表示分区已按窗口 ORDER BY 排序，聚合走累计帧。
func windowValues(w *WindowExpr, rows []map[string]Value, idx []int, keys [][]Value, wi int, out [][]Value, args []Value) error {
	rank, dense := 1, 1
	// 累计帧的中间状态
	var sumF float64
	var sumI int64
	intOnly := true
	var decSum int64
	allDec := true
	var cnt int64
	var minV, maxV Value
	hasMin := false

	for pos, ri := range idx {
		// 名次：与前一行完全相同的排序键共享名次
		if pos > 0 {
			same := true
			for j := range w.Spec.OrderBy {
				if keys[pos][j].IsNull() && keys[pos-1][j].IsNull() {
					continue
				}
				if keys[pos][j].IsNull() != keys[pos-1][j].IsNull() {
					same = false
					break
				}
				if c, inc := cmpValues(keys[pos][j], keys[pos-1][j]); inc || c != 0 {
					same = false
					break
				}
			}
			rank = pos + 1
			if !same {
				dense++
			}
		}
		row := rows[ri]
		var val Value
		switch w.Fn.Name {
		case "row_number":
			val = IntVal(int64(pos + 1))
		case "rank":
			val = IntVal(int64(rank))
		case "dense_rank":
			val = IntVal(int64(dense))
		case "count":
			if w.Fn.Star {
				cnt++
				val = IntVal(cnt)
				break
			}
			v, err := eval(w.Fn.Arg, row, args)
			if err != nil {
				return err
			}
			if !v.IsNull() {
				cnt++
			}
			val = IntVal(cnt)
		case "sum", "avg":
			v, err := eval(w.Fn.Arg, row, args)
			if err != nil {
				return err
			}
			if !v.IsNull() {
				if f, ok := v.AsFloat(); ok {
					sumF += f
					if v.K == KInt {
						sumI += v.I
					} else {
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
			}
			if cnt == 0 {
				val = NullVal()
			} else if allDec && !intOnly {
				if w.Fn.Name == "avg" {
					val = DecVal(roundDiv(decSum, cnt))
				} else {
					val = DecVal(decSum)
				}
			} else if w.Fn.Name == "avg" {
				val = FloatVal(sumF / float64(cnt))
			} else if intOnly {
				val = IntVal(sumI)
			} else {
				val = FloatVal(sumF)
			}
		case "min", "max":
			v, err := eval(w.Fn.Arg, row, args)
			if err != nil {
				return err
			}
			if !v.IsNull() {
				if !hasMin {
					minV, maxV, hasMin = v, v, true
				} else {
					c, inc := cmpValues(v, minV)
					if !inc && c < 0 {
						minV = v
					}
					c, inc = cmpValues(v, maxV)
					if !inc && c > 0 {
						maxV = v
					}
				}
			}
			if !hasMin {
				val = NullVal()
			} else if w.Fn.Name == "min" {
				val = minV
			} else {
				val = maxV
			}
		default:
			return fmt.Errorf("sql: window function %q is not supported", w.Fn.Name)
		}
		out[ri][wi] = val
	}
	return nil
}

// windowWholePartition 处理没有 ORDER BY 的聚合窗口：整个分区算一次，每行同值。
// 排序类窗口（ROW_NUMBER/RANK/DENSE_RANK）在这里仍按分区内原始顺序编号。
func windowWholePartition(w *WindowExpr, rows []map[string]Value, idx []int, wi int, out [][]Value, args []Value) error {
	rank := 1
	var sumF float64
	var sumI int64
	intOnly := true
	var decSum int64
	allDec := true
	var cnt int64
	var minV, maxV Value
	hasMin := false
	for _, ri := range idx {
		if w.Fn.Star {
			cnt++
			continue
		}
		v, err := eval(w.Fn.Arg, rows[ri], args)
		if err != nil {
			return err
		}
		if !v.IsNull() {
			if f, ok := v.AsFloat(); ok {
				sumF += f
				if v.K == KInt {
					sumI += v.I
				} else {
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
			}
			cnt++
			if !hasMin {
				minV, maxV, hasMin = v, v, true
			} else {
				if c, inc := cmpValues(v, minV); !inc && c < 0 {
					minV = v
				}
				if c, inc := cmpValues(v, maxV); !inc && c > 0 {
					maxV = v
				}
			}
		}
	}
	for pos, ri := range idx {
		var val Value
		switch w.Fn.Name {
		case "row_number":
			val = IntVal(int64(pos + 1))
		case "rank", "dense_rank":
			val = IntVal(int64(rank))
		case "count":
			val = IntVal(cnt)
		case "sum":
			if cnt == 0 {
				val = NullVal()
			} else if allDec && !intOnly {
				val = DecVal(decSum)
			} else if intOnly {
				val = IntVal(sumI)
			} else {
				val = FloatVal(sumF)
			}
		case "avg":
			if cnt == 0 {
				val = NullVal()
			} else if allDec && !intOnly {
				val = DecVal(roundDiv(decSum, cnt))
			} else {
				val = FloatVal(sumF / float64(cnt))
			}
		case "min":
			if !hasMin {
				val = NullVal()
			} else {
				val = minV
			}
		case "max":
			if !hasMin {
				val = NullVal()
			} else {
				val = maxV
			}
		default:
			return fmt.Errorf("sql: window function %q is not supported", w.Fn.Name)
		}
		out[ri][wi] = val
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
	wv, err := computeWindows(vals, wins, args)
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
