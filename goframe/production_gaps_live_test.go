package goframe

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gogf/gf/v2/database/gdb"
	"github.com/gogf/gf/v2/os/gtime"
)

// TestEmbeddedGoFrameProductionGaps exercises every P0/P1 GoFrame production
// fix against the real signed embedded Talon Core runtime.
func TestEmbeddedGoFrameProductionGaps(t *testing.T) {
	if os.Getenv("TALON_TEST_EMBEDDED_NATIVE") != "1" {
		t.Skip("embedded native acceptance requires TALON_TEST_EMBEDDED_NATIVE=1")
	}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "TALON_NATIVE_") {
			t.Fatalf("embedded GoFrame test has explicit native policy %s", name)
		}
	}

	ctx := context.Background()

	t.Run("nested_transactions_and_cold_table_fields", func(t *testing.T) {
		for _, maxOpen := range []int{1, 4} {
			maxOpen := maxOpen
			t.Run(string(rune('0'+maxOpen))+"_conns", func(t *testing.T) {
				db, err := gdb.New(gdb.ConfigNode{
					Type:             DriverName,
					Name:             t.TempDir(),
					MaxOpenConnCount: maxOpen,
				})
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close(ctx)

				// Create cold tables outside explicit transaction; do NOT query TableFields before tx.
				if _, err := db.Exec(ctx, "CREATE TABLE cold_users (id BIGINT PRIMARY KEY, email TEXT NOT NULL UNIQUE, meta JSONB, status INT NOT NULL)"); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(ctx, "CREATE TABLE cold_audit (id BIGINT PRIMARY KEY, user_id BIGINT NOT NULL, note TEXT)"); err != nil {
					t.Fatal(err)
				}

				type userStatus uint8
				type userRow struct {
					Id     uint64          `orm:"id"`
					Email  string          `orm:"email"`
					Meta   json.RawMessage `orm:"meta"`
					Status userStatus      `orm:"status"`
				}
				type auditRow struct {
					Id     int64  `orm:"id"`
					UserId uint64 `orm:"user_id"`
					Note   string `orm:"note"`
				}

				// Outer tx operates on cold_users (triggers TableFields inside tx!).
				// Inner nested tx operates on cold_audit and intentionally rolls back via SAVEPOINT.
				err = db.Transaction(ctx, func(ctx context.Context, tx gdb.TX) error {
					if _, err := tx.Model("cold_users").Ctx(ctx).Save(userRow{
						Id:     1001,
						Email:  "boss@cora.ai",
						Meta:   json.RawMessage(`{"plan":"pro"}`),
						Status: userStatus(1),
					}); err != nil {
						return err
					}

					// Nested transaction returning an error must roll back ONLY inner savepoint.
					nestedErr := db.Transaction(ctx, func(ctx context.Context, innerTx gdb.TX) error {
						if _, err := innerTx.Model("cold_audit").Ctx(ctx).Insert(auditRow{
							Id:     1,
							UserId: 1001,
							Note:   "should rollback",
						}); err != nil {
							return err
						}
						return context.Canceled
					})
					if nestedErr == nil {
						t.Fatal("expected inner nested transaction error")
					}

					// Second nested transaction succeeds and commits via RELEASE SAVEPOINT.
					return db.Transaction(ctx, func(ctx context.Context, innerTx gdb.TX) error {
						_, err := innerTx.Model("cold_audit").Ctx(ctx).Insert(auditRow{
							Id:     2,
							UserId: 1001,
							Note:   "committed via nested tx",
						})
						return err
					})
				})
				if err != nil {
					t.Fatalf("outer transaction failed: %v", err)
				}

				// Verify outer user row and second audit row persisted, while first audit row rolled back.
				var gotUser userRow
				if err := db.Model("cold_users").Ctx(ctx).Where("id", uint64(1001)).Scan(&gotUser); err != nil {
					t.Fatalf("scan user: %v", err)
				}
				if gotUser.Email != "boss@cora.ai" || gotUser.Status != 1 {
					t.Fatalf("gotUser=%+v", gotUser)
				}
				if count, err := db.Model("cold_audit").Ctx(ctx).Count(); err != nil || count != 1 {
					t.Fatalf("audit count=%d err=%v (want 1)", count, err)
				}
				row, err := db.Model("cold_audit").Ctx(ctx).Where("id", 2).One()
				if err != nil || row["note"].String() != "committed via nested tx" {
					t.Fatalf("audit row=%v err=%v", row, err)
				}

				// Verify db.BeginWithOptions + tx.Model("cold").Ctx(plainCtx).Save/Update
				// does NOT deadlock on pool=1 or return busy on pool=4.
				if _, err := db.Exec(ctx, "CREATE TABLE cold_begin (id BIGINT PRIMARY KEY, val TEXT)"); err != nil {
					t.Fatal(err)
				}
				tx, err := db.BeginWithOptions(ctx, gdb.DefaultTxOptions())
				if err != nil {
					t.Fatal(err)
				}
				plainCtx := context.Background()
				if _, err := tx.Model("cold_begin").Ctx(plainCtx).Save(struct {
					Id  uint64 `orm:"id"`
					Val string `orm:"val"`
				}{Id: 1, Val: "via-begin-opts"}); err != nil {
					_ = tx.Rollback()
					t.Fatalf("tx.Model.Ctx(plainCtx).Save on cold table failed: %v", err)
				}
				if _, err := tx.Model("cold_begin").Ctx(plainCtx).Where("id", 1).Data(struct {
					Val string `orm:"val"`
				}{Val: "updated-in-tx"}).Update(); err != nil {
					_ = tx.Rollback()
					t.Fatalf("tx.Model.Ctx(plainCtx).Update on cold table failed: %v", err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				beginRow, err := db.Model("cold_begin").Ctx(ctx).Where("id", 1).One()
				if err != nil || beginRow["val"].String() != "updated-in-tx" {
					t.Fatalf("cold_begin row=%v err=%v", beginRow, err)
				}

				// Verify GetSchema() works with TableFields.
				fields, err := db.TableFields(ctx, "cold_users", db.GetSchema())
				if err != nil || fields["id"] == nil || fields["email"] == nil {
					t.Fatalf("TableFields with GetSchema() failed: fields=%v err=%v", fields, err)
				}
			})
		}
	})

	t.Run("temporal_soft_delete_join_pagination_and_literals", func(t *testing.T) {
		db, err := gdb.New(gdb.ConfigNode{
			Type: DriverName,
			Name: t.TempDir(),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close(ctx)

		for _, ddl := range []string{
			"CREATE TABLE gf_accounts (id BIGINT PRIMARY KEY, name TEXT NOT NULL, birth_date DATE, created_at TIMESTAMP, updated_at TIMESTAMP, deleted_at TIMESTAMP)",
			"CREATE TABLE gf_devices (id BIGINT PRIMARY KEY, account_id BIGINT NOT NULL, ua TEXT NOT NULL)",
		} {
			if _, err := db.Exec(ctx, ddl); err != nil {
				t.Fatal(err)
			}
		}

		type accountDO struct {
			Id        interface{} `orm:"id"`
			Name      interface{} `orm:"name"`
			BirthDate interface{} `orm:"birth_date"`
		}
		type accountEntity struct {
			Id        int64       `orm:"id"`
			Name      string      `orm:"name"`
			CreatedAt *gtime.Time `orm:"created_at"`
			UpdatedAt *gtime.Time `orm:"updated_at"`
			DeletedAt *gtime.Time `orm:"deleted_at"`
		}

		// Auto created_at / updated_at on Insert.
		for i := int64(1); i <= 5; i++ {
			if _, err := db.Model("gf_accounts").Ctx(ctx).Data(accountDO{
				Id:   i,
				Name: "user-" + string(rune('0'+i)),
			}).Insert(); err != nil {
				t.Fatalf("insert account %d: %v", i, err)
			}
			if _, err := db.Model("gf_devices").Ctx(ctx).Data(struct {
				Id        int64  `orm:"id"`
				AccountId int64  `orm:"account_id"`
				Ua        string `orm:"ua"`
			}{
				Id:        i,
				AccountId: i,
				Ua:        "Mozilla/5.0 (Macintosh; Intel Mac OS X)",
			}).Insert(); err != nil {
				t.Fatalf("insert device %d: %v", i, err)
			}
		}

		// Scan TIMESTAMP back into *gtime.Time and verify non-zero realistic year.
		var acc accountEntity
		if err := db.Model("gf_accounts").Ctx(ctx).Where("id", 1).Scan(&acc); err != nil {
			t.Fatalf("scan account: %v", err)
		}
		if acc.CreatedAt == nil || acc.CreatedAt.Year() < 2020 {
			t.Fatalf("auto created_at invalid: %+v", acc)
		}
		if acc.DeletedAt != nil {
			t.Fatalf("expected nil deleted_at, got %v", acc.DeletedAt)
		}

		// Soft delete account #5 and verify default query excludes it while Unscoped includes it.
		if _, err := db.Model("gf_accounts").Ctx(ctx).Where("id", 5).Delete(); err != nil {
			t.Fatalf("soft delete: %v", err)
		}
		if count, err := db.Model("gf_accounts").Ctx(ctx).Count(); err != nil || count != 4 {
			t.Fatalf("active count=%d err=%v (want 4)", count, err)
		}
		if count, err := db.Model("gf_accounts").Ctx(ctx).Unscoped().Count(); err != nil || count != 5 {
			t.Fatalf("unscoped count=%d err=%v (want 5)", count, err)
		}

		// JOIN + Page(2, 2) must return exactly 2 rows (ids 3 and 4), NOT all 4 rows.
		joinedPage, err := db.Model("gf_accounts", "a").Ctx(ctx).
			InnerJoin("gf_devices", "d", "a.id=d.account_id").
			Fields("a.id, a.name, d.ua").
			OrderAsc("a.id").
			Page(2, 2).
			All()
		if err != nil {
			t.Fatalf("JOIN Page(2, 2) failed: %v", err)
		}
		if len(joinedPage) != 2 || joinedPage[0]["id"].Int64() != 3 || joinedPage[1]["id"].Int64() != 4 {
			t.Fatalf("JOIN Page(2, 2) returned %v (want ids 3, 4)", joinedPage)
		}

		// LockUpdate must fail fast rather than silently running without a lock.
		if _, err := db.Model("gf_accounts").Ctx(ctx).Where("id", 1).LockUpdate().One(); err == nil {
			t.Fatal("LockUpdate unexpectedly succeeded")
		}

		// Raw SQL with semicolon and RETURNING inside string literal must work.
		if _, err := db.Exec(ctx, "INSERT INTO gf_devices (id, account_id, ua) VALUES (99, 1, 'Safari; returning soon')"); err != nil {
			t.Fatalf("string literal with semicolon/RETURNING failed: %v", err)
		}

		// Verify explicit time.Time roundtrip on TIMESTAMP column.
		fixed := time.Date(2026, 12, 23, 10, 20, 30, 0, time.UTC)
		if _, err := db.Exec(ctx, "UPDATE gf_accounts SET updated_at = ? WHERE id = ?", fixed, 1); err != nil {
			t.Fatalf("update time.Time: %v", err)
		}
		var updated time.Time
		master, err := db.Master()
		if err != nil {
			t.Fatal(err)
		}
		if err := master.QueryRowContext(ctx, "SELECT updated_at FROM gf_accounts WHERE id = ?", 1).Scan(&updated); err != nil {
			t.Fatalf("raw sql.Rows.Scan(&time.Time) failed: %v", err)
		}
		if !updated.Equal(fixed) {
			t.Fatalf("roundtrip time=%v, want %v", updated, fixed)
		}

		// Verify DATE, DECIMAL, and JSONB (string/map) via Model.Insert + Scan.
		if _, err := db.Exec(ctx, "CREATE TABLE gf_typed_ledger (id BIGINT PRIMARY KEY, biz_date DATE, amount DECIMAL(18, 6) NOT NULL, payload JSONB)"); err != nil {
			t.Fatal(err)
		}
		bizDate := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
		if _, err := db.Model("gf_typed_ledger").Ctx(ctx).Data(struct {
			Id      int64          `orm:"id"`
			BizDate time.Time      `orm:"biz_date"`
			Amount  string         `orm:"amount"`
			Payload map[string]any `orm:"payload"`
		}{
			Id:      1,
			BizDate: bizDate,
			Amount:  "12.345678",
			Payload: map[string]any{"provider": "email", "ok": true},
		}).Insert(); err != nil {
			t.Fatalf("typed ledger insert: %v", err)
		}
		var ledger struct {
			Id      int64       `orm:"id"`
			BizDate *gtime.Time `orm:"biz_date"`
			Amount  string      `orm:"amount"`
			Payload string      `orm:"payload"`
		}
		if err := db.Model("gf_typed_ledger").Ctx(ctx).Where("id", 1).Scan(&ledger); err != nil {
			t.Fatalf("typed ledger scan: %v", err)
		}
		if ledger.BizDate == nil || ledger.BizDate.Format("Y-m-d") != "2026-12-23" {
			t.Fatalf("biz_date=%v, want 2026-12-23", ledger.BizDate)
		}
		if ledger.Amount != "12.345678" {
			t.Fatalf("amount=%q, want 12.345678", ledger.Amount)
		}
		if !strings.Contains(ledger.Payload, `"provider"`) {
			t.Fatalf("payload=%q", ledger.Payload)
		}

		// Verify json.RawMessage passed directly to db.Exec (not expanded as byte slice!).
		if _, err := db.Exec(ctx, "UPDATE gf_typed_ledger SET payload = ? WHERE id = ?", json.RawMessage(`{"updated":true}`), 1); err != nil {
			t.Fatalf("db.Exec with json.RawMessage failed: %v", err)
		}
		updatedLedger, err := db.Model("gf_typed_ledger").Ctx(ctx).Where("id", 1).One()
		if err != nil || !strings.Contains(updatedLedger["payload"].String(), `"updated"`) {
			t.Fatalf("updatedLedger=%v err=%v", updatedLedger, err)
		}
	})
}
