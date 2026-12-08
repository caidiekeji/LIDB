package engine

// 迁移用的原始读写：不分表、不走记录语义，只搬键值。
//
// 为什么需要它：改分片数时必须把「记录 + 字段索引 + 排序索引 + TTL 两侧键 + 集合元数据 + API Key」
// 原样搬到新分片。走公开接口做不到——公开接口没有「列出所有表」「列出所有向量 id」，
// 也没有「写一个索引键」；按接口重放还会因为 TTL 已过期、字段值超长等情况丢数据。
// 这两个方法只给 cmd/lidbctl 与 shard.Reshard 用，不接入 HTTP。

// exportBatch 是 Export 的单批大小：太大占内存，太小 WAL 往返多。
const exportBatch = 2000

// ExportRaw 按 key 升序把全库键值流式交给 fn。fn 拿到的是副本，可以放心持有。
// 与 replica.go 的 Export（带游标的增量变更流）区分：这个是全量的原始键值，给迁移用。
func (e *Engine) ExportRaw(fn func(key string, val []byte) error) error {
	after := ""
	for {
		kv, err := e.db.NewSnapshot().Scan(after, "", exportBatch)
		if err != nil {
			return err
		}
		if len(kv) == 0 {
			return nil
		}
		for _, p := range kv {
			if err := fn(p.Key, p.Value); err != nil {
				return err
			}
		}
		if len(kv) < exportBatch {
			return nil
		}
		// 游标前进到本批最后一条之后：键里不含 \x00，追加 \x00 即「严格大于」。
		after = kv[len(kv)-1].Key + "\x00"
	}
}

// RawPut 批量写原始键值（一次 WriteBatch / 一条 WAL 记录）。
// 值会被拷贝；keys 里的键允许任意前缀（迁移场景必须能写索引键）。
func (e *Engine) RawPut(puts map[string][]byte) error {
	if len(puts) == 0 {
		return nil
	}
	_, err := e.db.WriteBatch(puts, nil)
	return err
}

// RawCount 统计全部键数量（迁移后的完整性校验用）。
func (e *Engine) RawCount() (int, error) {
	n := 0
	err := e.ExportRaw(func(string, []byte) error { n++; return nil })
	return n, err
}
