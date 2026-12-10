package sqlcore

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// 全文检索（倒排索引）
//
// 为什么自己做一层而不是「交给外部 ES」：单库规模下的商品标题/订单备注检索，
// 一次网络往返 + 一个额外系统要运维，成本远高于把倒排索引放进同一个 LSM。
// 需要的只是「按词找主键」这一步，剩下的过滤、排序、分页本来就能用 SQL 表达。
//
// 索引长什么样：
//
//	__lidb_fts       id = "<表>|<列>"        → {"tokenizer":"cjk-bigram"}
//	__lidb_fts_idx   id = "<表>|<列>|<词>|<主键>" → {}
//
// 词的顺序即 id 顺序，所以「以某个词开头」就是一次前缀翻页（ScanPage 的 after 游标），
// 不需要新的存储接口。主键放在最后一段，因此同一个词命中的主键天然有序。
//
// 切词：拉丁字母/数字按连续段（长度 ≥2，避免 a/the 这种噪音），中文按「单字 + 双字」
// 都入索引——双字保证「手机壳」能整词命中，单字保证「华为手机」这种混排里
// 「手机」也能被「手机壳」的查询召回一部分（这是召回率与索引体积的折中）。

const (
	ftsConfigTable = "__lidb_fts"
	ftsIndexTable  = "__lidb_fts_idx"
	// ftsMaxTerms 是一次 MATCH 允许展开的词数上限，防止有人贴一篇长文当查询。
	ftsMaxTerms = 64
	// ftsMaxHits 是命中文档数上限：超过就要求加条件，而不是把 20 万个主键搬进 IN 列表。
	ftsMaxHits = 50000
)

// ftsColumns 返回这张表上建了全文索引的列（小写）。
//
// 配置按「一张表一条记录」存（id = 表名，doc = {"cols":[...]}）：写路径每行都要问一次
// 「这张表有没有全文索引」，如果按 (表|列) 存就得全表扫一遍配置，写会立刻慢一个量级。
func (s *Session) ftsColumns(table string) (map[string]bool, error) {
	out := map[string]bool{}
	row, err := s.db.store.Get(ftsConfigTable, strings.ToLower(table))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return out, nil
		}
		return out, err
	}
	var cfg struct {
		Cols []string `json:"cols"`
	}
	if err := json.Unmarshal(row.Doc, &cfg); err != nil {
		return out, err
	}
	for _, c := range cfg.Cols {
		out[strings.ToLower(c)] = true
	}
	return out, nil
}

func (s *Session) saveFTSColumns(table string, cols map[string]bool) error {
	key := strings.ToLower(table)
	var list []string
	for c := range cols {
		list = append(list, c)
	}
	sort.Strings(list)
	if len(list) == 0 {
		if _, err := s.db.store.Del(ftsConfigTable, key, -1); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		return nil
	}
	raw, _ := json.Marshal(map[string]any{"cols": list, "tokenizer": "cjk-bigram"})
	_, err := s.db.store.Put(ftsConfigTable, key, raw, -1)
	return err
}

// createFulltext 处理 CREATE FULLTEXT INDEX：登记配置，并把已有数据补进索引。
// 已有数据必须补：否则「建完索引却搜不到昨天写入的行」会被当成索引坏了。
func (s *Session) createFulltext(x *CreateFulltextStmt) (*Result, error) {
	sc, err := s.loadSchema(x.Table)
	if err != nil {
		return nil, err
	}
	if _, ok := sc.colType(x.Col); !ok {
		return nil, &ErrNoColumn{Name: x.Col, Table: x.Table}
	}
	cols, err := s.ftsColumns(x.Table)
	if err != nil {
		return nil, err
	}
	cols[strings.ToLower(x.Col)] = true
	if err := s.saveFTSColumns(x.Table, cols); err != nil {
		return nil, err
	}
	rows, err := s.scanAll(x.Table, nil, nil, 0)
	if err != nil {
		return nil, err
	}
	n := int64(0)
	var pending []WriteOp
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		err := s.ftsApply(pending)
		pending = pending[:0]
		return err
	}
	for _, r := range rows {
		vals := sc.typedVals(r.Doc)
		v, ok := vals[strings.ToLower(x.Col)]
		if !ok || v.K != KText {
			continue
		}
		pending = append(pending, ftsPutOps(x.Table, x.Col, r.ID, v.S)...)
		n++
		// 攒够一批就提交：回填是「一次性把历史都扫一遍」，
		// 攒到内存里等最后一次提交会让 10 万行表吃掉几百 MB。
		if len(pending) >= ftsMaxOpsPerBatch*4 {
			if err := flush(); err != nil {
				return nil, err
			}
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return &Result{Tag: fmt.Sprintf("CREATE FULLTEXT INDEX %d", n), Affected: n}, nil
}

func (s *Session) dropFulltext(x *CreateFulltextStmt) (*Result, error) {
	cols, err := s.ftsColumns(x.Table)
	if err != nil {
		return nil, err
	}
	delete(cols, strings.ToLower(x.Col))
	if err := s.saveFTSColumns(x.Table, cols); err != nil {
		return nil, err
	}
	// 索引条目按前缀扫出来逐条删：条数与该列的写入量成正比，删完才算真的删了。
	prefix := ftsPrefix(x.Table, x.Col)
	removed := 0
	cursor := ""
	for {
		rows, more, err := s.db.store.ScanPage(ftsIndexTable, cursor, pageSize)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				break
			}
			return nil, err
		}
		for _, r := range rows {
			if strings.HasPrefix(r.ID, prefix) {
				if _, err := s.db.store.Del(ftsIndexTable, r.ID, -1); err != nil && !errors.Is(err, ErrNotFound) {
					return nil, err
				}
				removed++
			}
		}
		if !more || len(rows) == 0 {
			break
		}
		cursor = rows[len(rows)-1].ID
	}
	return &Result{Tag: fmt.Sprintf("DROP FULLTEXT INDEX %d", removed)}, nil
}

// ftsSep 是倒排键内部的分隔符。不能用「|」：引擎的 validID 明确禁止它
// （那是键名里的保留字符），用它会让建索引直接报 bad record id。
// \x1f（unit separator）不可见，也不会出现在分词结果、表名或主键里。
const ftsSep = "\x1f"

// ftsPrefix 是「表+列」的倒排键前缀。
func ftsPrefix(table, col string) string {
	return strings.ToLower(table) + ftsSep + strings.ToLower(col) + ftsSep
}

// ftsDocKey 是「表+列+词+主键」的完整倒排键。
func ftsDocKey(table, col, tok, id string) string {
	return ftsPrefix(table, col) + tok + ftsSep + id
}

// ftsMaxOpsPerBatch 是倒排索引单次提交的操作数上限，留出余量小于 engine.MaxBatchOps。
const ftsMaxOpsPerBatch = 900

// ftsPutOps 返回「写入这段文本的词条」这一组操作（不提交）。
func ftsPutOps(table, col, id, text string) []WriteOp {
	toks := tokenize(text)
	ops := make([]WriteOp, 0, len(toks))
	for _, tok := range toks {
		ops = append(ops, WriteOp{ID: ftsDocKey(table, col, tok, id), Doc: json.RawMessage(`{}`), ExpectTs: -1})
	}
	return ops
}

// ftsDelOps 返回「删除这段文本的词条」这一组操作（不提交）。
func ftsDelOps(table, col, id, text string) []WriteOp {
	toks := tokenize(text)
	ops := make([]WriteOp, 0, len(toks))
	for _, tok := range toks {
		ops = append(ops, WriteOp{ID: ftsDocKey(table, col, tok, id), Del: true, ExpectTs: -1})
	}
	return ops
}

// ftsApply 把一组倒排改动分批提交。
//
// 为什么必须分批而不是逐条 Put：一行中文文本能切出几十个词条（单字+双字），
// 逐条提交就是几十次 fsync/行。5 万行建索引时这是 120 万次提交——
// 真机上直接跑不完（120 秒超时都没结束）。按批提交后是「行数/900」次提交。
func (s *Session) ftsApply(ops []WriteOp) error {
	for i := 0; i < len(ops); i += ftsMaxOpsPerBatch {
		end := i + ftsMaxOpsPerBatch
		if end > len(ops) {
			end = len(ops)
		}
		if _, err := s.db.store.Batch(ftsIndexTable, ops[i:end]); err != nil {
			return err
		}
	}
	return nil
}

// ftsPut 把一段文本按词写进倒排索引（主键固定，重复写是幂等的）。
func (s *Session) ftsPut(table, col, id, text string) error {
	return s.ftsApply(ftsPutOps(table, col, id, text))
}

// ftsDel 把一段文本的词条删掉（更新/删除行时用旧值来删）。
func (s *Session) ftsDel(table, col, id, text string) error {
	return s.ftsApply(ftsDelOps(table, col, id, text))
}

// ftsSync 按「先删旧词、再写新词」维护某一行的索引。old/new 都是整行文档。
func (s *Session) ftsSync(table string, sc *Schema, id string, oldDoc, newDoc []byte) error {
	cols, err := s.ftsColumns(table)
	if err != nil || len(cols) == 0 {
		return err
	}
	var ops []WriteOp
	if oldDoc != nil {
		oldVals := sc.typedVals(oldDoc)
		for col := range cols {
			if v, ok := oldVals[col]; ok && v.K == KText {
				ops = append(ops, ftsDelOps(table, col, id, v.S)...)
			}
		}
	}
	if newDoc != nil {
		newVals := sc.typedVals(newDoc)
		for col := range cols {
			if v, ok := newVals[col]; ok && v.K == KText {
				ops = append(ops, ftsPutOps(table, col, id, v.S)...)
			}
		}
	}
	return s.ftsApply(ops)
}

// tokenize 切词：拉丁/数字连续段 + 中文单字与双字。返回去重后的词表（已小写）。
func tokenize(text string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(w string) {
		if w == "" || seen[w] {
			return
		}
		seen[w] = true
		out = append(out, w)
	}
	var word strings.Builder
	var han []rune
	flushWord := func() {
		if word.Len() >= 2 { // 单字母不建索引：噪音大于收益
			add(strings.ToLower(word.String()))
		}
		word.Reset()
	}
	flushHan := func() {
		for i, r := range han {
			add(string(r))
			if i+1 < len(han) {
				add(string(han[i : i+2]))
			}
		}
		han = han[:0]
	}
	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r):
			flushWord()
			han = append(han, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushHan()
			word.WriteRune(unicode.ToLower(r))
		default:
			flushWord()
			flushHan()
		}
	}
	flushWord()
	flushHan()
	return out
}

// queryTerms 把查询串切成「必须全部命中」的词（AND 语义）。
func queryTerms(q string) []string {
	terms := tokenize(q)
	if len(terms) > ftsMaxTerms {
		terms = terms[:ftsMaxTerms]
	}
	return terms
}

// ftsIDs 返回命中「全部词」的主键集合。词之间取交集：查「华为 手机」时，
// 两个词都要出现的文档才算命中——OR 会让「只提了手机」的几十万条把结果淹掉。
func (s *Session) ftsIDs(table, col, query string) ([]string, error) {
	terms := queryTerms(query)
	if len(terms) == 0 {
		return nil, fmt.Errorf("sql: MATCH needs at least one searchable term")
	}
	prefixBase := ftsPrefix(table, col)
	var hit map[string]bool
	for _, tok := range terms {
		prefix := prefixBase + tok + ftsSep
		// 按前缀区间取页（引擎的 ListPage 有 idPrefix 参数，直接从区间起点 seek）。
		// 早先一律用 ScanPage 从表头扫、再逐条 HasPrefix 过滤：20 万条倒排记录每次全过一遍，
		// 一个查不到的词也要 138ms，命中 1.3 万条要 528ms。前缀区间只有该词自己的记录。
		upper := prefix + "\U0010FFFF" // 区间上界：越过它说明该词的记录已经结束
		ids := map[string]bool{}
		cursor := ""
		for {
			rows, more, err := s.ftsIndexPage(prefix, cursor)
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					break
				}
				return nil, err
			}
			for _, r := range rows {
				if r.ID > upper {
					more = false
					break
				}
				if !strings.HasPrefix(r.ID, prefix) {
					continue
				}
				ids[strings.TrimPrefix(r.ID, prefix)] = true
			}
			if !more || len(rows) == 0 {
				break
			}
			cursor = rows[len(rows)-1].ID
			if len(ids) > ftsMaxHits {
				return nil, fmt.Errorf("sql: MATCH term %q hits more than %d documents; add another condition or a longer query", tok, ftsMaxHits)
			}
		}
		if hit == nil {
			hit = ids
		} else {
			for id := range hit {
				if !ids[id] {
					delete(hit, id)
				}
			}
		}
		// 不能在交集为空时提前返回：倒排里没有事务未提交的行，但本事务刚插进去的
		// 文档可能就命中这个词（BEGIN; INSERT; SELECT … MATCH; COMMIT 会查出 0 行）。
	}
	if s.tx != nil {
		hit = s.ftsOverlayTx(table, col, terms, hit)
	}
	if len(hit) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(hit))
	for id := range hit {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

// ftsOverlayTx 把本事务未提交的写并入倒排命中集：新增/改写的行不在倒排里要补判，
// 删除或改词的行在倒排里还留着旧词要剔掉。判定复用 tokenize，与建索引同一套切分，
// 否则「查得到但插不进」这类不一致会很难查。
func (s *Session) ftsOverlayTx(table, col string, terms []string, hit map[string]bool) map[string]bool {
	sc, err := s.loadSchema(table)
	if err != nil {
		return hit
	}
	for _, w := range s.tx.writes {
		if w.table != table {
			continue
		}
		if w.op.Del {
			delete(hit, w.op.ID)
			continue
		}
		text := ""
		for name, v := range sc.typedVals(w.op.Doc) {
			if strings.EqualFold(name, col) && v.K == KText {
				text = v.S
				break
			}
		}
		if ftsTextHits(text, terms) {
			if hit == nil {
				hit = map[string]bool{}
			}
			hit[w.op.ID] = true
		} else {
			delete(hit, w.op.ID)
		}
	}
	return hit
}

// ftsTextHits 判断一段正文是否同时包含全部检索词（与倒排的交集语义一致）。
func ftsTextHits(text string, terms []string) bool {
	if text == "" || len(terms) == 0 {
		return false
	}
	have := make(map[string]bool, 8)
	for _, tok := range tokenize(text) {
		have[tok] = true
	}
	for _, t := range terms {
		if !have[t] {
			return false
		}
	}
	return true
}

// ftsIndexPage 取倒排表里「主键以 prefix 开头」的一页；after 是上一页最后一行的完整
// 主键（空串表示从区间起点开始）。
//
// 有前缀扫描能力的 store（引擎）走 ListPage 的 idPrefix，直接 seek 到该词的区间；
// 没有的（测试用的内存实现）退回全表翻页，由调用方按 HasPrefix 过滤——慢但结果一样。
func (s *Session) ftsIndexPage(prefix, after string) ([]Row, bool, error) {
	type prefixPager interface {
		ScanPagePrefix(table, prefix, after string, limit int) ([]Row, bool, error)
	}
	if p, ok := s.db.store.(prefixPager); ok {
		return p.ScanPagePrefix(ftsIndexTable, prefix, after, pageSize)
	}
	return s.db.store.ScanPage(ftsIndexTable, after, pageSize)
}

// matchCols 收集一个 WHERE 里出现的 MATCH 列；同一列出现多次只取第一个。
func collectMatches(e Expr) []*MatchExpr {
	var out []*MatchExpr
	var walk func(Expr)
	walk = func(e Expr) {
		switch x := e.(type) {
		case *MatchExpr:
			out = append(out, x)
		case *BinaryExpr:
			walk(x.L)
			walk(x.R)
		case *UnaryExpr:
			walk(x.X)
		case *InExpr:
			walk(x.X)
		case *BetweenExpr:
			walk(x.X)
			walk(x.Lo)
			walk(x.Hi)
		}
	}
	walk(e)
	return out
}

// rewriteMatches 把 WHERE 里的 MATCH 换成 `__lidb_id IN (...)`。
//
// 为什么走改写而不是在 eval 里查索引：eval 是纯函数（没有 Store），
// 让它在求值过程中去扫索引会让「一条查询扫多少行」变得不可预测；
// 先算一次主键集合再当普通谓词用，执行计划与代价都还是原来那一套。
func (s *Session) rewriteMatches(where Expr, table string) (Expr, error) {
	ms := collectMatches(where)
	if len(ms) == 0 {
		return where, nil
	}
	cols, err := s.ftsColumns(table)
	if err != nil {
		return nil, err
	}
	for _, m := range ms {
		if !cols[strings.ToLower(m.Col)] {
			return nil, fmt.Errorf("sql: no fulltext index on %s(%s); run CREATE FULLTEXT INDEX first", table, m.Col)
		}
	}
	// 多个 MATCH 时逐个求交：语义上「AND」本来就该是交集。
	ids, err := s.ftsIDs(table, ms[0].Col, ms[0].Query)
	if err != nil {
		return nil, err
	}
	for _, m := range ms[1:] {
		more, err := s.ftsIDs(table, m.Col, m.Query)
		if err != nil {
			return nil, err
		}
		set := map[string]bool{}
		for _, id := range more {
			set[id] = true
		}
		kept := ids[:0]
		for _, id := range ids {
			if set[id] {
				kept = append(kept, id)
			}
		}
		ids = kept
	}
	// 一个都没命中就把 WHERE 换成恒假：`IN ()` 不是合法 SQL，pkIn 会拒它，
	// 于是整条查询退回全表扫——5 万行换回一个空结果，实测 136ms。
	if len(ids) == 0 {
		return &LitExpr{V: BoolVal(false)}, nil
	}
	list := make([]Expr, len(ids))
	for i, id := range ids {
		list[i] = &LitExpr{V: TextVal(id)}
	}
	repl := Expr(&InExpr{X: &ColExpr{Name: rowIDCol}, List: list})
	var sub func(Expr) Expr
	sub = func(e Expr) Expr {
		if _, ok := e.(*MatchExpr); ok {
			return repl
		}
		if b, ok := e.(*BinaryExpr); ok {
			return &BinaryExpr{Op: b.Op, L: sub(b.L), R: sub(b.R)}
		}
		return e
	}
	return sub(where), nil
}
