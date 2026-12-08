package sqlcore

import "testing"

// TestColumnRefsScoped 覆盖「同名列来自不同表」这个 0.18 会误伤的场景。
func TestColumnRefsScoped(t *testing.T) {
	schema := map[string][]string{
		"orders":    {"id", "customer_id", "status", "card_no"},
		"customers": {"id", "name", "phone"},
		"payments":  {"id", "order_id", "amount"},
	}
	resolve := func(table string) ([]string, bool) {
		c, ok := schema[table]
		return c, ok
	}
	find := func(hits []ColumnHit, name string) []ColumnHit {
		var out []ColumnHit
		for _, h := range hits {
			if h.Name == name {
				out = append(out, h)
			}
		}
		return out
	}
	exact := func(hits []ColumnHit, name, table string) bool {
		for _, h := range find(hits, name) {
			if h.Exact && h.Table == table {
				return true
			}
		}
		return false
	}
	anyInexact := func(hits []ColumnHit, name string) bool {
		for _, h := range find(hits, name) {
			if !h.Exact {
				return true
			}
		}
		return false
	}

	t.Run("qualified", func(t *testing.T) {
		hits, err := ColumnRefsScoped("SELECT customers.phone FROM orders JOIN customers ON orders.customer_id = customers.id", resolve)
		if err != nil {
			t.Fatal(err)
		}
		if !exact(hits, "phone", "customers") {
			t.Fatalf("phone should belong to customers: %+v", hits)
		}
		if !exact(hits, "customer_id", "orders") {
			t.Fatalf("customer_id should belong to orders: %+v", hits)
		}
	})

	t.Run("bare unique", func(t *testing.T) {
		// phone 只有 customers 有：裸名也能定到具体表
		hits, err := ColumnRefsScoped("SELECT name FROM customers WHERE phone = '1'", resolve)
		if err != nil {
			t.Fatal(err)
		}
		if !exact(hits, "phone", "customers") || !exact(hits, "name", "customers") {
			t.Fatalf("bare unique columns should resolve: %+v", hits)
		}
	})

	t.Run("bare ambiguous", func(t *testing.T) {
		// id 两张表都有：不猜
		hits, err := ColumnRefsScoped("SELECT id FROM orders JOIN customers ON orders.customer_id = customers.id", resolve)
		if err != nil {
			t.Fatal(err)
		}
		if !anyInexact(hits, "id") {
			t.Fatalf("ambiguous id must be inexact: %+v", hits)
		}
	})

	t.Run("alias", func(t *testing.T) {
		hits, err := ColumnRefsScoped("SELECT c.phone FROM orders o JOIN customers c ON o.customer_id = c.id", resolve)
		if err != nil {
			t.Fatal(err)
		}
		if !exact(hits, "phone", "customers") {
			t.Fatalf("alias c should resolve to customers: %+v", hits)
		}
		if !exact(hits, "customer_id", "orders") {
			t.Fatalf("alias o should resolve to orders: %+v", hits)
		}
	})

	t.Run("subquery scope", func(t *testing.T) {
		hits, err := ColumnRefsScoped("SELECT id FROM orders WHERE amount IN (SELECT amount FROM payments)", resolve)
		if err != nil {
			t.Fatal(err)
		}
		// orders 没有 amount，payments 有 —— 但内层子查询作用域才有 payments
		if !exact(hits, "amount", "payments") {
			t.Fatalf("subquery column should resolve to payments: %+v", hits)
		}
	})

	t.Run("correlated", func(t *testing.T) {
		hits, err := ColumnRefsScoped("SELECT id FROM orders WHERE EXISTS (SELECT 1 FROM payments WHERE payments.order_id = orders.id)", resolve)
		if err != nil {
			t.Fatal(err)
		}
		if !exact(hits, "order_id", "payments") || !exact(hits, "id", "orders") {
			t.Fatalf("correlated refs should resolve on both sides: %+v", hits)
		}
	})

	t.Run("derived table unknown", func(t *testing.T) {
		hits, err := ColumnRefsScoped("SELECT card_no FROM (SELECT card_no FROM orders) x", resolve)
		if err != nil {
			t.Fatal(err)
		}
		// 外层 card_no 来自派生表：归属不可知（内层那次引用仍是 orders.card_no）
		var outerExact bool
		for _, h := range hits {
			if h.Name == "card_no" && h.Exact && h.Table == "orders" {
				outerExact = true
			}
		}
		if !outerExact {
			t.Fatalf("inner reference should resolve to orders: %+v", hits)
		}
	})

	t.Run("update and delete", func(t *testing.T) {
		hits, err := ColumnRefsScoped("UPDATE orders SET status = 'x' WHERE card_no = '1'", resolve)
		if err != nil {
			t.Fatal(err)
		}
		if !exact(hits, "status", "orders") || !exact(hits, "card_no", "orders") {
			t.Fatalf("update columns should resolve to orders: %+v", hits)
		}
		hits, err = ColumnRefsScoped("DELETE FROM customers WHERE phone = '1'", resolve)
		if err != nil {
			t.Fatal(err)
		}
		if !exact(hits, "phone", "customers") {
			t.Fatalf("delete columns should resolve to customers: %+v", hits)
		}
	})

	t.Run("no schema falls back unknown", func(t *testing.T) {
		hits, err := ColumnRefsScoped("SELECT phone FROM customers", func(string) ([]string, bool) { return nil, false })
		if err != nil {
			t.Fatal(err)
		}
		if !anyInexact(hits, "phone") {
			t.Fatalf("unknown schema must stay inexact: %+v", hits)
		}
	})
}
