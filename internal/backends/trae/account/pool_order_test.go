package account

import (
	"context"
	"reflect"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/store"
)

func newPoolOrderStore(t *testing.T) (*Store, *store.DB) {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewStore(db, nil, 1), db
}

func insertOrderTestAccount(t *testing.T, db *store.DB, id, poolID string, sortOrder int, createdAt int64) {
	t.Helper()
	if _, err := db.Write().Exec(
		"INSERT INTO accounts(id,user_id,label,status,pool_id,sort_order,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)",
		id, "u-"+id, id, StatusActive, poolID, sortOrder, createdAt, createdAt,
	); err != nil {
		t.Fatalf("insert account %s: %v", id, err)
	}
}

func listAccountIDs(t *testing.T, st *Store) []string {
	t.Helper()
	records, err := st.List(context.Background())
	if err != nil {
		t.Fatalf("list accounts: %v", err)
	}
	ids := make([]string, 0, len(records))
	for _, rec := range records {
		ids = append(ids, rec.ID)
	}
	return ids
}

func poolSortOrders(t *testing.T, st *Store) map[string]int {
	t.Helper()
	records, err := st.List(context.Background())
	if err != nil {
		t.Fatalf("list accounts: %v", err)
	}
	out := make(map[string]int, len(records))
	for _, rec := range records {
		out[rec.ID] = rec.PoolSortOrder
	}
	return out
}

func TestSetPoolOrderIndependentFromGlobalOrder(t *testing.T) {
	ctx := context.Background()
	st, db := newPoolOrderStore(t)
	insertOrderTestAccount(t, db, "a1", "p1", 0, 1)
	insertOrderTestAccount(t, db, "a2", "p1", 1, 2)
	insertOrderTestAccount(t, db, "a3", "p1", 2, 3)
	insertOrderTestAccount(t, db, "b1", "p2", 3, 4)
	insertOrderTestAccount(t, db, "b2", "p2", 4, 5)
	insertOrderTestAccount(t, db, "u1", "", 5, 6)
	insertOrderTestAccount(t, db, "u2", "", 6, 7)

	// 重排 p1：只改 p1 的池内排序位，全局顺序和其他池不受影响
	got, err := st.SetPoolOrder(ctx, "p1", []string{"a3", "a2", "a1"})
	if err != nil {
		t.Fatalf("set pool order: %v", err)
	}
	if want := []string{"a3", "a2", "a1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("pool order = %v, want %v", got, want)
	}
	if want := []string{"a1", "a2", "a3", "b1", "b2", "u1", "u2"}; !reflect.DeepEqual(listAccountIDs(t, st), want) {
		t.Fatalf("global order changed: %v", listAccountIDs(t, st))
	}
	orders := poolSortOrders(t, st)
	if orders["a3"] != 0 || orders["a2"] != 1 || orders["a1"] != 2 {
		t.Fatalf("p1 pool orders = %v", orders)
	}
	if orders["b1"] != 0 || orders["b2"] != 0 {
		t.Fatalf("p2 pool orders should be untouched: %v", orders)
	}

	// 重排未分组：同样独立
	if _, err := st.SetPoolOrder(ctx, "", []string{"u2", "u1"}); err != nil {
		t.Fatalf("set ungrouped order: %v", err)
	}
	orders = poolSortOrders(t, st)
	if orders["u2"] != 0 || orders["u1"] != 1 {
		t.Fatalf("ungrouped orders = %v", orders)
	}
	if orders["a3"] != 0 || orders["a2"] != 1 || orders["a1"] != 2 {
		t.Fatalf("p1 pool orders changed: %v", orders)
	}

	// 重排全部：只改全局顺序，池内排序位不变
	all := []string{"b2", "u2", "a1", "b1", "u1", "a3", "a2"}
	if _, err := st.SetOrder(ctx, all); err != nil {
		t.Fatalf("set global order: %v", err)
	}
	if !reflect.DeepEqual(listAccountIDs(t, st), all) {
		t.Fatalf("global order = %v, want %v", listAccountIDs(t, st), all)
	}
	orders = poolSortOrders(t, st)
	if orders["a3"] != 0 || orders["a2"] != 1 || orders["a1"] != 2 || orders["u2"] != 0 || orders["u1"] != 1 {
		t.Fatalf("pool orders changed after global reorder: %v", orders)
	}
}

func TestSetPoolAppendsToTargetPoolEnd(t *testing.T) {
	ctx := context.Background()
	st, db := newPoolOrderStore(t)
	insertOrderTestAccount(t, db, "a1", "p1", 0, 1)
	insertOrderTestAccount(t, db, "a2", "p1", 1, 2)
	insertOrderTestAccount(t, db, "b1", "p2", 2, 3)
	if _, err := st.SetPoolOrder(ctx, "p1", []string{"a2", "a1"}); err != nil {
		t.Fatalf("set pool order: %v", err)
	}

	// 移入 p1：追加到 p1 末尾
	if err := st.SetPool(ctx, "b1", "p1"); err != nil {
		t.Fatalf("move account into pool: %v", err)
	}
	orders := poolSortOrders(t, st)
	if orders["a2"] != 0 || orders["a1"] != 1 || orders["b1"] != 2 {
		t.Fatalf("pool orders after move in = %v", orders)
	}

	// 移出到未分组：池内排序位清空
	if err := st.SetPool(ctx, "b1", ""); err != nil {
		t.Fatalf("move account out of pool: %v", err)
	}
	if got := poolSortOrders(t, st)["b1"]; got != 0 {
		t.Fatalf("pool sort order after move out = %d, want 0", got)
	}

	// 清空池子：所有账号回未分组并清空池内排序位
	if _, err := st.ClearPool(ctx, "p1"); err != nil {
		t.Fatalf("clear pool: %v", err)
	}
	records, err := st.List(ctx)
	if err != nil {
		t.Fatalf("list accounts: %v", err)
	}
	for _, rec := range records {
		if rec.PoolID != "" || rec.PoolSortOrder != 0 {
			t.Fatalf("account %s after clear pool: pool=%q order=%d", rec.ID, rec.PoolID, rec.PoolSortOrder)
		}
	}
}
