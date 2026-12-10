package sqlcore

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// 角色与 GRANT
//
// 为什么在库里做而不是只靠 API Key：Key 的 permissions 是「一把钥匙能碰哪些表」，
// 是静态配置，改一次要重启或重新签发；而权限在业务里是会长大的东西
// （新同学入职、外包只给只读、审计要能查谁有 DELETE）。把它做成库里的对象，
// 就能用 SQL 改、能跟着备份/复制走、也能在审计里查到「这个角色是谁给的」。
//
// 语义按 SQL 标准的最小集：
//   CREATE ROLE r                      建角色
//   DROP ROLE r                        删角色（先清掉它的授权与成员关系）
//   GRANT SELECT, INSERT ON t TO r     表级权限（ALL = 五种全给）
//   GRANT r1 TO r2                     角色继承：r2 拥有 r1 的全部权限
//   REVOKE ... 同上反向
//
// 谁可以改：只有 admin 身份的会话。否则一把 write Key 可以给自己 GRANT ALL，
// 权限模型就成了摆设——这一点没有「方便」的余地。

const (
	roleTable  = "__lidb_roles"
	grantTable = "__lidb_grants"

	privSelect = "select"
	privInsert = "insert"
	privUpdate = "update"
	privDelete = "delete"
	privDDL    = "ddl"
)

var allPrivs = []string{privSelect, privInsert, privUpdate, privDelete, privDDL}

// Identity 是「这条会话是谁」。Roles 为空且非 Admin 时不做表级判定，
// 沿用 API Key 自己的 scope/tables（兼容既有部署：没启用角色的库行为不变）。
type Identity struct {
	Name  string   `json:"name,omitempty"`
	Roles []string `json:"roles,omitempty"`
	Admin bool     `json:"admin,omitempty"`
}

// Empty 报告这个身份是否需要做表级权限判定。
func (id Identity) Empty() bool { return !id.Admin && len(id.Roles) == 0 }

// SetIdentity 设置本 DB 产出的会话身份（API 层按 Key 调用）。
func (d *DB) SetIdentity(id Identity) { d.identity = id }

// Identity 返回当前 DB 的身份。
func (d *DB) Identity() Identity { return d.identity }

type roleRecord struct {
	Members []string `json:"members,omitempty"` // 继承自哪些角色
}

type grantRecord struct {
	Tables map[string][]string `json:"tables,omitempty"` // 表名（或 "*"）→ 权限列表
}

// loadRole / saveRole / loadGrants / saveGrants 直接走 Store 的键值面，
// 不建 SQL 表：这些是元数据，不该出现在 SHOW TABLES 里，也不该被普通用户 SELECT。
func (s *Session) loadRole(name string) (roleRecord, bool, error) {
	var rec roleRecord
	row, err := s.db.store.Get(roleTable, strings.ToLower(name))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return rec, false, nil
		}
		return rec, false, err
	}
	if err := json.Unmarshal(row.Doc, &rec); err != nil {
		return rec, false, err
	}
	return rec, true, nil
}

func (s *Session) saveRole(name string, rec roleRecord) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = s.db.store.Put(roleTable, strings.ToLower(name), raw, -1)
	return err
}

func (s *Session) loadGrants(role string) (grantRecord, error) {
	var rec grantRecord
	row, err := s.db.store.Get(grantTable, strings.ToLower(role))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return rec, nil
		}
		return rec, err
	}
	if err := json.Unmarshal(row.Doc, &rec); err != nil {
		return rec, err
	}
	return rec, nil
}

func (s *Session) saveGrants(role string, rec grantRecord) error {
	if len(rec.Tables) == 0 {
		// 没有权限就别留一条空记录：否则 DROP ROLE 之后还会残留「幽灵授权」。
		_, err := s.db.store.Del(grantTable, strings.ToLower(role), -1)
		return err
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = s.db.store.Put(grantTable, strings.ToLower(role), raw, -1)
	return err
}

// privileges 汇总一个身份的全部表权限（含角色继承）。
// 继承深度上限 16：防止有人用环状授权把解析拖死（建环时也会被拒）。
func (s *Session) privileges() (map[string]map[string]bool, error) {
	out := map[string]map[string]bool{}
	seen := map[string]bool{}
	queue := append([]string(nil), s.identity.Roles...)
	for depth := 0; len(queue) > 0 && depth < 16; depth++ {
		var next []string
		for _, r := range queue {
			r = strings.ToLower(r)
			if r == "" || seen[r] {
				continue
			}
			seen[r] = true
			gr, err := s.loadGrants(r)
			if err != nil {
				return nil, err
			}
			for tbl, list := range gr.Tables {
				if out[tbl] == nil {
					out[tbl] = map[string]bool{}
				}
				for _, p := range list {
					out[tbl][strings.ToLower(p)] = true
				}
			}
			role, ok, err := s.loadRole(r)
			if err != nil {
				return nil, err
			}
			if ok {
				next = append(next, role.Members...)
			}
		}
		queue = next
	}
	return out, nil
}

// hasPriv 报告身份对某张表是否有某个权限（"*" 是全局授予）。
func (s *Session) hasPriv(priv, table string) (bool, error) {
	if s.identity.Admin || s.identity.Empty() {
		return true, nil
	}
	privs, err := s.privileges()
	if err != nil {
		return false, err
	}
	_, tname := SplitTable(table)
	for _, key := range []string{table, tname, "*"} {
		if set := privs[key]; set != nil && (set[priv] || set["all"]) {
			return true, nil
		}
	}
	return false, nil
}

// errNoPriv 统一成 42501（insufficient_privilege），SQLState 认 "permission denied"。
func errNoPriv(ident Identity, priv, table string) error {
	who := ident.Name
	if who == "" {
		who = strings.Join(ident.Roles, ",")
	}
	// 包 ErrForbidden：HTTP 层据此回 403 而不是 400。
	// 越权是「知道你是谁、但你没这个权限」，和写错 SQL 是两件事。
	return fmt.Errorf("%w: sql: permission denied: identity %q lacks %s on %q", ErrForbidden, who, strings.ToUpper(priv), table)
}

// authorize 在语句执行前做表级判定。只认「明确的表 + 明确的操作」，
// 认不出的形状不拦（拦错比放过更糟：会让合法查询莫名失败）。
func (s *Session) authorize(st Stmt) error {
	if s.identity.Admin || s.identity.Empty() {
		return nil
	}
	check := func(priv, table string) error {
		if table == "" {
			return nil
		}
		ok, err := s.hasPriv(priv, table)
		if err != nil {
			return err
		}
		if !ok {
			return errNoPriv(s.identity, priv, table)
		}
		return nil
	}
	switch x := st.(type) {
	case *SelectStmt:
		if err := check(privSelect, x.Table); err != nil {
			return err
		}
		for _, j := range x.Joins {
			if err := check(privSelect, j.Table); err != nil {
				return err
			}
		}
		if x.FromSub != nil {
			if err := s.authorize(x.FromSub); err != nil {
				return err
			}
		}
	case *UnionStmt:
		for _, part := range x.Parts {
			if err := s.authorize(part); err != nil {
				return err
			}
		}
	case *InsertStmt:
		if err := check(privInsert, x.Table); err != nil {
			return err
		}
		if x.Sel != nil {
			if err := s.authorize(x.Sel); err != nil {
				return err
			}
		}
	case *UpdateStmt:
		return check(privUpdate, x.Table)
	case *DeleteStmt:
		return check(privDelete, x.Table)
	case *CreateTableStmt:
		return check(privDDL, x.Name)
	case *DropTableStmt:
		return check(privDDL, x.Name)
	case *AlterStmt:
		return check(privDDL, x.Table)
	case *CreateIndexStmt:
		return check(privDDL, x.Table)
	}
	return nil
}

// ---- 语句执行体 ----

func (s *Session) requireAdmin(what string) error {
	if s.identity.Admin {
		return nil
	}
	// 没设身份（CLI / 单机脚本）时保持旧行为：库的主人就是进程的主人。
	if s.identity.Empty() && s.identity.Name == "" {
		return nil
	}
	return fmt.Errorf("%w: sql: permission denied: only an admin identity may %s", ErrForbidden, what)
}

func (s *Session) createRole(x *CreateRoleStmt) (*Result, error) {
	if err := s.requireAdmin("create roles"); err != nil {
		return nil, err
	}
	name := strings.ToLower(x.Name)
	if !validRoleName(name) {
		return nil, fmt.Errorf("sql: bad role name %q", x.Name)
	}
	if _, ok, err := s.loadRole(name); err != nil {
		return nil, err
	} else if ok {
		if x.IfNotExists {
			return &Result{Tag: "CREATE ROLE"}, nil
		}
		return nil, fmt.Errorf("sql: role %q already exists", x.Name)
	}
	if err := s.saveRole(name, roleRecord{}); err != nil {
		return nil, err
	}
	return &Result{Tag: "CREATE ROLE"}, nil
}

func (s *Session) dropRole(x *DropRoleStmt) (*Result, error) {
	if err := s.requireAdmin("drop roles"); err != nil {
		return nil, err
	}
	name := strings.ToLower(x.Name)
	_, ok, err := s.loadRole(name)
	if err != nil {
		return nil, err
	}
	if !ok {
		if x.IfExists {
			return &Result{Tag: "DROP ROLE"}, nil
		}
		return nil, fmt.Errorf("sql: role %q does not exist", x.Name)
	}
	// 清授权
	if _, err := s.db.store.Del(grantTable, name, -1); err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	// 从所有角色的成员列表里摘掉它，避免留下「指向已删除角色」的继承边
	rows, err := s.scanAll(roleTable, nil, nil, false)
	if err == nil {
		for _, r := range rows {
			var rec roleRecord
			if json.Unmarshal(r.Doc, &rec) == nil && len(rec.Members) > 0 {
				kept := rec.Members[:0]
				changed := false
				for _, m := range rec.Members {
					if strings.EqualFold(m, name) {
						changed = true
						continue
					}
					kept = append(kept, m)
				}
				if changed {
					raw, _ := json.Marshal(roleRecord{Members: kept})
					if _, err := s.db.store.Put(roleTable, r.ID, raw, -1); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	if _, err := s.db.store.Del(roleTable, name, -1); err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	return &Result{Tag: "DROP ROLE"}, nil
}

func (s *Session) grantPrivs(x *GrantStmt) (*Result, error) {
	if err := s.requireAdmin("grant privileges"); err != nil {
		return nil, err
	}
	if x.ToRole == "" { // GRANT r1 TO r2：角色继承
		return s.grantRoleMember(x)
	}
	role := strings.ToLower(x.ToRole)
	if _, ok, err := s.loadRole(role); err != nil {
		return nil, err
	} else if !ok {
		return nil, fmt.Errorf("sql: role %q does not exist (CREATE ROLE first)", x.ToRole)
	}
	table := x.Table
	if table != "" {
		table = strings.ToLower(table)
	}
	rec, err := s.loadGrants(role)
	if err != nil {
		return nil, err
	}
	if rec.Tables == nil {
		rec.Tables = map[string][]string{}
	}
	if x.Revoke {
		set := map[string]bool{}
		for _, p := range rec.Tables[table] {
			set[p] = true
		}
		for _, p := range x.Privs {
			delete(set, strings.ToLower(p))
		}
		var left []string
		for p := range set {
			left = append(left, p)
		}
		sort.Strings(left)
		if len(left) == 0 {
			delete(rec.Tables, table)
		} else {
			rec.Tables[table] = left
		}
	} else {
		set := map[string]bool{}
		for _, p := range rec.Tables[table] {
			set[p] = true
		}
		for _, p := range x.Privs {
			set[strings.ToLower(p)] = true
		}
		var list []string
		for p := range set {
			list = append(list, p)
		}
		sort.Strings(list)
		rec.Tables[table] = list
	}
	if err := s.saveGrants(role, rec); err != nil {
		return nil, err
	}
	tag := "GRANT"
	if x.Revoke {
		tag = "REVOKE"
	}
	return &Result{Tag: tag}, nil
}

// grantRoleMember：GRANT r1 TO r2 = r2 继承 r1 的权限；REVOKE 反向断开。
// 建环直接拒绝：环不会让权限更大，只会让「谁给的权限」永远查不清。
func (s *Session) grantRoleMember(x *GrantStmt) (*Result, error) {
	child := strings.ToLower(x.ToMember)
	parent := strings.ToLower(x.FromRole)
	if child == parent {
		return nil, fmt.Errorf("sql: role %q cannot inherit itself", child)
	}
	childRec, ok, err := s.loadRole(child)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("sql: role %q does not exist", x.ToMember)
	}
	if _, ok, err := s.loadRole(parent); err != nil {
		return nil, err
	} else if !ok {
		return nil, fmt.Errorf("sql: role %q does not exist", x.FromRole)
	}
	if !x.Revoke {
		if cyc, err := s.roleReaches(parent, child, 0); err != nil {
			return nil, err
		} else if cyc {
			return nil, fmt.Errorf("sql: granting %q to %q would create a cycle", x.FromRole, x.ToMember)
		}
	}
	var members []string
	found := false
	for _, m := range childRec.Members {
		if strings.EqualFold(m, parent) {
			found = true
			if x.Revoke {
				continue
			}
		}
		members = append(members, m)
	}
	if !x.Revoke && !found {
		members = append(members, parent)
	}
	if err := s.saveRole(child, roleRecord{Members: members}); err != nil {
		return nil, err
	}
	tag := "GRANT ROLE"
	if x.Revoke {
		tag = "REVOKE ROLE"
	}
	return &Result{Tag: tag}, nil
}

// roleReaches 判断 from 是否能沿继承边走到 target（用于建环检测）。
func (s *Session) roleReaches(from, target string, depth int) (bool, error) {
	if depth > 16 {
		return false, nil
	}
	if strings.EqualFold(from, target) {
		return true, nil
	}
	rec, ok, err := s.loadRole(from)
	if err != nil || !ok {
		return false, err
	}
	for _, m := range rec.Members {
		if hit, err := s.roleReaches(m, target, depth+1); err != nil || hit {
			return hit, err
		}
	}
	return false, nil
}

// listGrants 回答 SHOW GRANTS [FOR role]：把库里的授权摊平成表，便于审计与排错。
func (s *Session) listGrants(role string) (*Result, error) {
	type row struct{ role, object, privs string }
	var out []row
	addGrants := func(name string, rec grantRecord) {
		var objs []string
		for o := range rec.Tables {
			objs = append(objs, o)
		}
		sort.Strings(objs)
		for _, o := range objs {
			privs := append([]string(nil), rec.Tables[o]...)
			sort.Strings(privs)
			out = append(out, row{name, o, strings.Join(privs, ",")})
		}
	}
	if role != "" {
		rec, err := s.loadGrants(strings.ToLower(role))
		if err != nil {
			return nil, err
		}
		addGrants(strings.ToLower(role), rec)
	} else {
		rows, err := s.scanAll(grantTable, nil, nil, false)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			var rec grantRecord
			if json.Unmarshal(r.Doc, &rec) == nil {
				addGrants(r.ID, rec)
			}
		}
	}
	res := &Result{Columns: []string{"role", "object", "privileges"}, Tag: fmt.Sprintf("SHOW %d", len(out))}
	for _, r := range out {
		res.Rows = append(res.Rows, []Value{TextVal(r.role), TextVal(r.object), TextVal(r.privs)})
	}
	return res, nil
}

func validRoleName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

// normalizePrivs 把 GRANT 后面的权限词规范成内部名；ALL 展开成五种。
func normalizePrivs(list []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, p := range list {
		switch strings.ToLower(p) {
		case "all", "all privileges":
			for _, q := range allPrivs {
				if !seen[q] {
					out = append(out, q)
					seen[q] = true
				}
			}
		case "select", "insert", "update", "delete", "ddl", "create", "alter", "drop":
			q := strings.ToLower(p)
			// CREATE/ALTER/DROP 统一记成 ddl：这个引擎的 DDL 权限粒度就是「能不能改结构」。
			if q == "create" || q == "alter" || q == "drop" {
				q = privDDL
			}
			if !seen[q] {
				out = append(out, q)
				seen[q] = true
			}
		default:
			return nil, fmt.Errorf("sql: unknown privilege %q (expected SELECT/INSERT/UPDATE/DELETE/DDL/ALL)", p)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("sql: GRANT needs at least one privilege")
	}
	return out, nil
}
