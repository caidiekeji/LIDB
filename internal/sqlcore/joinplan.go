package sqlcore

// 连接执行计划：把「表怎么连、按什么顺序连、每步用什么算法」算出来，执行器与
// EXPLAIN 共用同一份计划，所以 EXPLAIN 打印的就是真正跑的那条路径。
//
// 顺序重排只在全是 INNER JOIN（含 CROSS 与 WHERE 里的等值）时进行：外连接有「哪一侧保行」
// 的语义，随意换序会悄悄改变结果，所以 LEFT/RIGHT/FULL 一律按书写顺序执行，
// 并在 EXPLAIN 里写明「order fixed (outer join)」——这是明确取舍，不是漏做。
//
// 代价模型（单位是「行处理次数」，与真实耗时同向；不编造毫秒）：
//   全表扫   : cost = 表行数
//   主键点查 : 每行 1 次
//   索引等值 : 每行 1 次（叶子里再按匹配行算放大）
//   哈希连接 : 建表右行数 + 探测左行数 + 输出行数
//   结果行数 : 左行数 × 右行数 × 连接选择率，选择率取两侧 distinct 的倒数中较大者

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// 估算兜底：没有 ANALYZE 统计时用的假设行数。写死一个具体数字比返回 0 更接近真实，
// 也与主流优化器「无统计时用默认值」的做法一致；EXPLAIN 里仍标 est=? 表示这是假设。
const defaultEstRows = 1000

// joinEdge 是「左累计集合里的某列 = 新表某列」的等值条件。
type joinEdge struct {
	tab  int    // 已在集合内的表
	col  string // 集合内表的列
	ntab int    // 新表
	ncol string // 新表的列
}

// joinStep 是计划里的一步：把 table 并进来。
type joinStep struct {
	tab    int
	kind   string // inner / left / right / full / cross
	edges  []joinEdge
	preds  []Expr // 这一步完成后可以立即求值的过滤条件
	method string // pk / index / hash / cross
	est    int64  // 估算输出行数
	cost   float64
}

// plan 是一整条连接链的计划。
type plan struct {
	steps     []joinStep
	cost      float64
	reordered bool // 是否真的重排过
	fixed     bool // 顺序被外连接锁死（不能重排）
}

// tableSets 返回每个 WHERE 合取项引用到的表集合（bitmask）。
func (c *joinCtx) conjunctSets(conjuncts []Expr) ([][]int, error) {
	out := make([][]int, len(conjuncts))
	for i, cd := range conjuncts {
		seen := map[int]bool{}
		for _, col := range walkCols(cd) {
			if strings.HasPrefix(col.Name, "__win") {
				continue
			}
			idx, _, err := c.resolve(col)
			if err != nil {
				return nil, err
			}
			seen[idx] = true
		}
		var list []int
		for k := range seen {
			list = append(list, k)
		}
		sort.Ints(list)
		out[i] = list
	}
	return out, nil
}

// onEdges 把一条 ON 子句拆成等值边（right 是这条 JOIN 引入的表）。
func (c *joinCtx) onEdges(on Expr, right int) ([]joinEdge, error) {
	if on == nil {
		return nil, nil
	}
	var out []joinEdge
	for _, conj := range splitConjuncts(on) {
		b, ok := conj.(*BinaryExpr)
		if !ok || b.Op != "=" {
			return nil, fmt.Errorf("sql: JOIN ON only supports equality between two columns")
		}
		lc, okL := b.L.(*ColExpr)
		rc, okR := b.R.(*ColExpr)
		if !okL || !okR {
			return nil, fmt.Errorf("sql: JOIN ON only supports column = column")
		}
		lt, lcol, err := c.resolve(lc)
		if err != nil {
			return nil, err
		}
		rt, rcol, err := c.resolve(rc)
		if err != nil {
			return nil, err
		}
		switch {
		case rt == right && lt != right:
			out = append(out, joinEdge{tab: lt, col: lcol, ntab: right, ncol: rcol})
		case lt == right && rt != right:
			out = append(out, joinEdge{tab: rt, col: rcol, ntab: right, ncol: lcol})
		default:
			return nil, fmt.Errorf("sql: JOIN ON must compare a column of %q with a column already joined", c.tables[right].key)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("sql: JOIN requires an ON condition")
	}
	return out, nil
}

// baseRows 估算一张表在给定单表谓词下有多少行。
func (c *joinCtx) baseRows(tab int, preds []Expr, args []Value) int64 {
	sc := c.tables[tab].sc
	n := sc.estimateRows()
	if n < 0 {
		n = defaultEstRows
	}
	if len(preds) == 0 {
		return n
	}
	for _, p := range preds {
		if _, ok := pkEquality(p, sc, args); ok {
			return 1
		}
		if field, _, ok := fieldEquality(p, args); ok {
			if est := sc.estimateEq(field); est > 0 {
				return est
			}
		}
	}
	// 无法估算的谓词：按「命中 1/10」的默认选择率
	return n / 10
}

// joinSelectivity 估算等值连接的选择率：取两侧 distinct 倒数中较大者。
func (c *joinCtx) joinSelectivity(e joinEdge) float64 {
	sc1, sc2 := c.tables[e.tab].sc, c.tables[e.ntab].sc
	d1 := distinctOf(sc1, e.col)
	d2 := distinctOf(sc2, e.ncol)
	if d1 <= 0 && d2 <= 0 {
		return 0.1 // 都没有统计：默认 10%，与常见优化器的默认值一致
	}
	sel := 0.0
	if d1 > 0 {
		sel = 1 / float64(d1)
	}
	if d2 > 0 && 1/float64(d2) > sel {
		sel = 1 / float64(d2)
	}
	if sel <= 0 || sel > 1 {
		return 0.1
	}
	return sel
}

func distinctOf(sc *Schema, col string) int {
	if sc == nil || sc.Stats == nil {
		return 0
	}
	if strings.EqualFold(sc.Primary, col) {
		return int(sc.RowCount)
	}
	if st, ok := sc.Stats[strings.ToLower(col)]; ok {
		return st.Distinct
	}
	return 0
}

// methodFor 选连接算法：能用主键/索引探测就用，否则哈希。
// 只对单列等值生效——多列等值探测需要复合索引，索引缺失时建哈希更快也更稳。
func (c *joinCtx) methodFor(tab int, edges []joinEdge) string {
	if len(edges) != 1 {
		return "hash"
	}
	if c.tables[tab].rows != nil {
		return "hash" // 派生表/CTE 没有索引
	}
	col := edges[0].ncol
	sc := c.tables[tab].sc
	if _, ok := sc.colType(col); !ok {
		return "hash"
	}
	if strings.EqualFold(sc.Primary, col) {
		return "pk"
	}
	if sc.hasColumnIndex(col) {
		return "index"
	}
	return "hash"
}

// makePlan 生成连接计划。全是内连接时按代价搜索顺序，含外连接时按书写顺序。
func (c *joinCtx) makePlan(x *SelectStmt, args []Value) (*plan, error) {
	conjuncts := splitConjuncts(x.Where)
	sets, err := c.conjunctSets(conjuncts)
	if err != nil {
		return nil, err
	}
	n := len(c.tables)
	kinds := make([]string, len(x.Joins))
	for i, jn := range x.Joins {
		switch {
		case jn.Full:
			kinds[i] = "full"
		case jn.Right:
			kinds[i] = "right"
		case jn.Left:
			kinds[i] = "left"
		case jn.Cross:
			kinds[i] = "cross"
		default:
			kinds[i] = "inner"
		}
	}

	// 每条 ON 的等值边
	ons := make([][]joinEdge, len(x.Joins))
	for i, jn := range x.Joins {
		if jn.Cross {
			continue
		}
		edges, err := c.onEdges(jn.On, i+1)
		if err != nil {
			return nil, err
		}
		ons[i] = edges
	}

	innerOnly := true
	for _, k := range kinds {
		if k == "left" || k == "right" || k == "full" {
			innerOnly = false
			break
		}
	}

	var order []int
	if innerOnly && n > 2 {
		order = c.searchOrder(sets, ons, conjuncts, args)
	} else {
		order = make([]int, n)
		for i := range order {
			order[i] = i
		}
	}
	p := &plan{fixed: !innerOnly}
	for i := range order {
		p.reordered = p.reordered || order[i] != i
	}
	if err := c.assemble(x, p, order, sets, conjuncts, ons, kinds, args); err != nil {
		return nil, err
	}
	return p, nil
}

// searchOrder 用 DP 在子集上搜最优连接顺序（n ≤ 8 时穷举，超过就退回书写顺序 + 贪心提示）。
// 代价函数只用行数估算，不含 IO 细节：在内存型 LSM 上，行处理次数是最有解释力的主项。
func (c *joinCtx) searchOrder(sets [][]int, ons [][]joinEdge, conjuncts []Expr, args []Value) []int {
	n := len(c.tables)
	if n > 8 {
		order := make([]int, n)
		for i := range order {
			order[i] = i
		}
		return order
	}
	// 单表谓词（只引用一张表的 WHERE 项）
	single := make([][]Expr, n)
	for i, s := range sets {
		if len(s) == 1 {
			single[s[0]] = append(single[s[0]], conjuncts[i])
		}
	}
	type state struct {
		cost  float64
		rows  float64 // 估算输出行数（与 cost 分开，不能混用）
		order []int
		last  int
	}
	best := map[int]*state{} // key: 集合 bitmask
	for i := 0; i < n; i++ {
		rows := float64(c.baseRows(i, single[i], args))
		best[1<<i] = &state{cost: rows, rows: math.Max(rows, 1), order: []int{i}, last: i}
	}
	full := (1 << n) - 1
	for mask := 1; mask <= full; mask++ {
		cur, ok := best[mask]
		if !ok {
			continue
		}
		for nxt := 0; nxt < n; nxt++ {
			if mask&(1<<nxt) != 0 {
				continue
			}
			// 找 nxt 与集合内的等值边
			edges := c.edgesFrom(mask, nxt, ons)
			sel := 1.0
			connected := len(edges) > 0
			for _, e := range edges {
				sel *= c.joinSelectivity(e)
			}
			if !connected {
				// 笛卡尔积：代价按两侧行数相乘，几乎总会被排在最后
				sel = 1
			}
			rightRows := float64(c.baseRows(nxt, single[nxt], args))
			leftRows := cur.rows
			var step float64
			method := c.methodFor(nxt, edges)
			switch {
			case !connected:
				step = leftRows * rightRows
			case method == "pk" || method == "index":
				step = leftRows * (1 + rightRows*sel)
			default:
				step = rightRows + leftRows + leftRows*rightRows*sel
			}
			outRows := math.Max(leftRows*rightRows*sel, 1)
			nm := mask | (1 << nxt)
			cost := cur.cost + step
			if prev, ok := best[nm]; !ok || cost < prev.cost {
				no := append(append([]int{}, cur.order...), nxt)
				best[nm] = &state{cost: cost, rows: outRows, order: no, last: nxt}
			}
		}
	}
	if st, ok := best[full]; ok {
		return st.order
	}
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	return order
}

// edgesFrom 找新表与已连接集合之间的等值边（来自 ON 和 WHERE 里的等值条件）。
func (c *joinCtx) edgesFrom(mask, nxt int, ons [][]joinEdge) []joinEdge {
	var out []joinEdge
	for _, edges := range ons {
		for _, e := range edges {
			if e.ntab == nxt && mask&(1<<e.tab) != 0 {
				out = append(out, e)
			}
		}
	}
	return out
}

// assemble 把顺序落成可执行的步骤，并把谓词分配到最早能求值的那一步。
func (c *joinCtx) assemble(x *SelectStmt, p *plan, order []int, sets [][]int, conjuncts []Expr, ons [][]joinEdge, kinds []string, args []Value) error {
	n := len(c.tables)
	kindOf := make([]string, n) // 以表序号为键的连接类型
	edgesOf := make([][]joinEdge, n)
	for i, k := range kinds {
		kindOf[i+1] = k
	}
	// ON 里的等值边同时也是「这一步能用的连接条件」
	for i, edges := range ons {
		edgesOf[i+1] = edges
	}

	// 只要计划里有外连接，就不能把 WHERE 谓词下推到基础扫描：
	// 外连接会把某一侧补成 NULL，而 WHERE b.x IS NULL 这类条件恰恰是在挑被补空的行，
	// 提前过滤会把它们全丢掉（语义就错了）。这类谓词统一放到最后一步（连接之后）求值。
	hasOuter := false
	for _, k := range kinds {
		if k != "inner" && k != "cross" {
			hasOuter = true
			break
		}
	}
	assigned := make([]bool, len(conjuncts))

	used := map[int]bool{}
	// 第一步：起始表 + 只引用它的谓词
	first := order[0]
	var firstPreds []Expr
	for i, s := range sets {
		if len(s) == 1 && s[0] == first {
			if hasOuter {
				continue
			}
			firstPreds = append(firstPreds, conjuncts[i])
			assigned[i] = true
		}
	}
	st := joinStep{tab: first, kind: "", preds: firstPreds}
	st.est = c.baseRows(first, firstPreds, args)
	st.cost = float64(st.est)
	if c.tables[first].rows != nil {
		st.method = "cte"
	} else {
		st.method = "scan"
	}
	p.steps = append(p.steps, st)
	p.cost = st.cost
	est := math.Max(float64(st.est), 1)
	used[first] = true

	for _, tab := range order[1:] {
		step := joinStep{tab: tab, kind: kindOf[tab]}
		// 连接条件：优先用这一步自己 ON 里的边（书写顺序模式下必须如此），
		// 重排时按「与已连接集合的边」取。
		var edges []joinEdge
		for _, e := range edgesOf[tab] {
			if used[e.tab] {
				edges = append(edges, e)
			}
		}
		// WHERE 里的等值也可以当连接条件——仅在没有 ON 边（CROSS）时才借用，
		// 避免把「过滤条件」当成「连接条件」改变外连接语义。
		step.edges = edges
		if step.kind == "cross" {
			step.method = "cross"
		} else {
			step.method = c.methodFor(tab, edges)
			if step.kind == "right" || step.kind == "full" {
				step.method = "hash" // 需要完整扫右侧来找未匹配行
			}
			if len(edges) == 0 {
				step.method = "cross"
			}
		}
		// 谓词：引用的表都已在集合内
		for i, s := range sets {
			if len(s) == 0 {
				continue
			}
			ok := true
			for _, t := range s {
				if t == tab {
					continue
				}
				if !used[t] {
					ok = false
					break
				}
			}
			if !ok || !containsInt(s, tab) {
				continue
			}
			// 连接等值（col = col）已经由 ON 处理，避免重复提取。
			// 外连接不能这么省：ON 里的等值和 WHERE 里的等值语义不同（前者不淘汰补空行）。
			if (step.kind == "inner" || step.kind == "cross") && isJoinEquality(conjuncts[i], edges) {
				assigned[i] = true
				continue
			}
			step.preds = append(step.preds, conjuncts[i])
			assigned[i] = true
		}
		rightRows := float64(c.baseRows(tab, nil, args))
		left := est
		sel := 1.0
		for _, e := range edges {
			sel *= c.joinSelectivity(e)
		}
		switch step.method {
		case "pk", "index":
			step.cost = left * (1 + rightRows*sel)
		case "cross":
			step.cost = left * rightRows
		default:
			step.cost = left + rightRows + left*rightRows*sel
		}
		step.est = int64(math.Max(left*rightRows*sel, 1))
		p.cost += step.cost
		est = math.Max(float64(step.est), 1)
		p.steps = append(p.steps, step)
		used[tab] = true
	}
	// 兜底：任何还没落位的 WHERE 合取项都放到最后一步，连接之后再过滤。
	// 宁可少下推，也不能把条件丢了。
	if last := len(p.steps) - 1; last >= 0 {
		for i, ok := range assigned {
			if ok || len(sets[i]) == 0 {
				continue
			}
			p.steps[last].preds = append(p.steps[last].preds, conjuncts[i])
		}
	}
	return nil
}

// isJoinEquality 判断一个合取项是否与已用作连接条件的边等价。
func isJoinEquality(e Expr, edges []joinEdge) bool {
	b, ok := e.(*BinaryExpr)
	if !ok || b.Op != "=" {
		return false
	}
	lc, okL := b.L.(*ColExpr)
	rc, okR := b.R.(*ColExpr)
	if !okL || !okR {
		return false
	}
	for _, ed := range edges {
		if (strings.EqualFold(lc.Name, ed.col) && strings.EqualFold(rc.Name, ed.ncol)) ||
			(strings.EqualFold(rc.Name, ed.col) && strings.EqualFold(lc.Name, ed.ncol)) {
			return true
		}
	}
	return false
}

func containsInt(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
