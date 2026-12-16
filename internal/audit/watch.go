package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// snapshotLimit bounds how many rows one update or delete snapshots. A write
// touching more rows than this is still recorded for the first ones only.
const snapshotLimit = 1000

const (
	keyStarted  = "audit:started_transaction"
	keySnapshot = "audit:snapshot"
)

type watcher struct {
	tables map[string]bool
	// ready turns true once audit_logs is known to exist: before migrations
	// have run there is nowhere to write, and a write on a watched table must
	// not fail for it (a migration that touches users, a test schema).
	ready atomic.Bool
	// keyed remembers, per table, whether it has an id column: a map insert
	// on PostgreSQL asks it back with RETURNING only then.
	keyed sync.Map
}

// Watch records every create, update and delete on the named tables through
// GORM callbacks. Each write runs in a transaction with its audit row (one is
// opened when the caller has none), so a change is never kept without its
// entry, and a failure to record undoes the change. Calling it again on the
// same connection does nothing.
func Watch(db *gorm.DB, tables ...string) error {
	if db == nil || len(tables) == 0 {
		return nil
	}
	if db.Callback().Create().Get("audit:record") != nil {
		return nil
	}

	w := &watcher{tables: make(map[string]bool, len(tables))}
	for _, table := range tables {
		if table = strings.TrimSpace(table); table != "" {
			w.tables[table] = true
		}
	}

	steps := []struct {
		name   string
		before func() error
		after  func() error
	}{
		{"create",
			func() error {
				return db.Callback().Create().Before("*").Register("audit:begin", w.begin(false))
			},
			func() error {
				return db.Callback().Create().After("*").Register("audit:record", w.finish(w.created))
			}},
		{"update",
			func() error {
				return db.Callback().Update().Before("*").Register("audit:begin", w.begin(true))
			},
			func() error {
				return db.Callback().Update().After("*").Register("audit:record", w.finish(w.changed))
			}},
		{"delete",
			func() error {
				return db.Callback().Delete().Before("*").Register("audit:begin", w.begin(true))
			},
			func() error {
				return db.Callback().Delete().After("*").Register("audit:record", w.finish(w.changed))
			}},
	}
	for _, step := range steps {
		if err := step.before(); err != nil {
			return fmt.Errorf("audit: %s callback: %w", step.name, err)
		}
		if err := step.after(); err != nil {
			return fmt.Errorf("audit: %s callback: %w", step.name, err)
		}
	}
	return nil
}

func (w *watcher) watched(db *gorm.DB) bool {
	if db.Error != nil || db.Statement == nil || skipped(db.Statement.Context) {
		return false
	}
	return w.tables[tableOf(db.Statement)]
}

func (w *watcher) available(db *gorm.DB) bool {
	if w.ready.Load() {
		return true
	}
	if db.Session(&gorm.Session{NewDB: true, Context: stmtContext(db.Statement)}).Migrator().HasTable(Table) {
		w.ready.Store(true)
		return true
	}
	return false
}

// begin opens a transaction when the caller has none, then, for an update or
// a delete, snapshots the rows the write is about to touch.
func (w *watcher) begin(snapshot bool) func(*gorm.DB) {
	return func(db *gorm.DB) {
		if !w.watched(db) || !w.available(db) {
			return
		}
		if _, inTx := db.Statement.ConnPool.(gorm.TxCommitter); !inTx {
			tx := db.Session(&gorm.Session{NewDB: true, Context: stmtContext(db.Statement)}).Begin()
			if tx.Error != nil {
				_ = db.AddError(tx.Error)
				return
			}
			db.Statement.ConnPool = tx.Statement.ConnPool
			db.InstanceSet(keyStarted, true)
		}
		if !snapshot {
			w.askCreatedID(db)
			return
		}

		rows, err := w.snapshot(db)
		if err != nil {
			_ = db.AddError(err)
			return
		}
		db.InstanceSet(keySnapshot, rows)
	}
}

// askCreatedID makes a map insert without a model (db.Table(t).Create(map))
// hand its new id back on PostgreSQL. SQLite and MySQL report it through
// LastInsertId, which GORM writes into the map as "@id"; PostgreSQL has no
// LastInsertId, and GORM asks for RETURNING only when it has a schema, so the
// entry would otherwise name no row.
func (w *watcher) askCreatedID(db *gorm.DB) {
	stmt := db.Statement
	if stmt.Schema != nil || db.Name() != "postgres" {
		return
	}
	if _, asked := stmt.Clauses["RETURNING"]; asked {
		return
	}
	switch stmt.Dest.(type) {
	case map[string]any, *map[string]any, *[]map[string]any:
	default:
		return
	}
	table := tableOf(stmt)
	keyed, known := w.keyed.Load(table)
	if !known {
		keyed = db.Session(&gorm.Session{NewDB: true, Context: stmtContext(stmt)}).Migrator().HasColumn(table, "id")
		w.keyed.Store(table, keyed)
	}
	if has, _ := keyed.(bool); has {
		stmt.AddClause(clause.Returning{Columns: []clause.Column{{Name: "id"}}})
	}
}

// finish records the entries, then commits or rolls back the transaction
// begin opened.
func (w *watcher) finish(record func(*gorm.DB) error) func(*gorm.DB) {
	return func(db *gorm.DB) {
		started, _ := db.InstanceGet(keyStarted)
		if db.Error == nil && db.Statement.RowsAffected > 0 && w.watched(db) && w.available(db) {
			if err := record(db); err != nil {
				_ = db.AddError(fmt.Errorf("audit: %w", err))
			}
		}
		if began, _ := started.(bool); !began {
			return
		}
		committer, ok := db.Statement.ConnPool.(gorm.TxCommitter)
		if !ok {
			return
		}
		if db.Error != nil {
			_ = committer.Rollback()
		} else if err := committer.Commit(); err != nil {
			_ = db.AddError(err)
		}
		db.Statement.ConnPool = db.ConnPool
	}
}

func (w *watcher) created(db *gorm.DB) error {
	table := tableOf(db.Statement)
	ids := createdIDs(db.Statement)
	if len(ids) == 0 {
		return Record(db.Statement.Context, w.session(db), Entry{Action: table + "." + Created, SubjectType: table})
	}
	rows, err := w.load(db, table, ids)
	if err != nil {
		return err
	}
	for _, id := range ids {
		changes := map[string]any{}
		for column, value := range rows[key(id)] {
			changes[column] = map[string]any{"to": value}
		}
		if err := Record(db.Statement.Context, w.session(db), Entry{
			Action: table + "." + Created, SubjectType: table, SubjectID: key(id), Changes: changes,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (w *watcher) changed(db *gorm.DB) error {
	table := tableOf(db.Statement)
	value, _ := db.InstanceGet(keySnapshot)
	before, _ := value.(map[string]map[string]any)
	if len(before) == 0 {
		return nil
	}
	ids := make([]any, 0, len(before))
	for id := range before {
		ids = append(ids, id)
	}
	after, err := w.load(db, table, ids)
	if err != nil {
		return err
	}

	for id, old := range before {
		current, exists := after[id]
		action, changes := classify(old, current, exists)
		if action == "" {
			continue
		}
		if err := Record(db.Statement.Context, w.session(db), Entry{
			Action: table + "." + action, SubjectType: table, SubjectID: id, Changes: changes,
		}); err != nil {
			return err
		}
	}
	return nil
}

// classify names what happened to one row between its two snapshots.
func classify(old, current map[string]any, exists bool) (string, map[string]any) {
	if !exists {
		return Deleted, nil
	}
	changes := diff(old, current)
	if len(changes) == 0 {
		return "", nil
	}
	wasDeleted, isDeleted := present(old["deleted_at"]), present(current["deleted_at"])
	switch {
	case !wasDeleted && isDeleted:
		return Deleted, changes
	case wasDeleted && !isDeleted:
		return Restored, changes
	}
	return Updated, changes
}

func present(value any) bool {
	if value == nil {
		return false
	}
	if text, ok := value.(string); ok {
		return text != ""
	}
	return true
}

func diff(old, current map[string]any) map[string]any {
	changes := map[string]any{}
	for column, value := range current {
		if !same(old[column], value) {
			changes[column] = map[string]any{"from": old[column], "to": value}
		}
	}
	return changes
}

func same(a, b any) bool {
	left, errA := json.Marshal(normalise(a))
	right, errB := json.Marshal(normalise(b))
	return errA == nil && errB == nil && string(left) == string(right)
}

func normalise(value any) any {
	if raw, ok := value.([]byte); ok {
		return string(raw)
	}
	return value
}

// session is a fresh handle on the statement's connection: inside the
// write's transaction, without its clauses.
func (w *watcher) session(db *gorm.DB) *gorm.DB {
	// The context goes in the same Session call: a later WithContext would
	// clone the write's own statement (its model, table and values).
	return db.Session(&gorm.Session{NewDB: true, SkipHooks: true, Context: Skip(stmtContext(db.Statement))})
}

// snapshot loads the rows an update or delete is about to touch, keyed by
// their primary key, soft-deleted rows included.
func (w *watcher) snapshot(db *gorm.DB) (map[string]map[string]any, error) {
	stmt := db.Statement
	query := w.session(db).Unscoped().Table(tableOf(stmt))
	if stmt.Schema != nil {
		// Conditions may name the primary key abstractly (Delete(&row, id)),
		// which only resolves against the model's schema. Unscoped: the
		// soft-delete condition is the write's own business.
		query = w.session(db).Unscoped().Model(stmt.Model)
	}

	conditions := false
	if where, ok := stmt.Clauses["WHERE"]; ok {
		if expression, ok := where.Expression.(clause.Where); ok && len(expression.Exprs) > 0 {
			query = query.Clauses(clause.Where{Exprs: append([]clause.Expression(nil), expression.Exprs...)})
			conditions = true
		}
	}
	if ids := modelIDs(stmt); len(ids) > 0 {
		query = query.Where(primaryKey(stmt)+" IN ?", ids)
		conditions = true
	}
	if !conditions && !db.AllowGlobalUpdate {
		// GORM refuses this write itself (ErrMissingWhereClause).
		return nil, nil
	}

	var rows []map[string]any
	if err := query.Limit(snapshotLimit).Find(&rows).Error; err != nil {
		return nil, err
	}
	return index(rows, primaryKey(stmt)), nil
}

func (w *watcher) load(db *gorm.DB, table string, ids []any) (map[string]map[string]any, error) {
	var rows []map[string]any
	pk := primaryKey(db.Statement)
	if err := w.session(db).Table(table).Where(pk+" IN ?", ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	return index(rows, pk), nil
}

func index(rows []map[string]any, pk string) map[string]map[string]any {
	out := make(map[string]map[string]any, len(rows))
	for _, row := range rows {
		id := key(row[pk])
		for column, value := range row {
			row[column] = normalise(value)
		}
		out[id] = row
	}
	return out
}

func key(id any) string {
	if raw, ok := id.([]byte); ok {
		return string(raw)
	}
	return fmt.Sprint(id)
}

func tableOf(stmt *gorm.Statement) string {
	table := stmt.Table
	if table == "" && stmt.Schema != nil {
		table = stmt.Schema.Table
	}
	if fields := strings.Fields(table); len(fields) > 0 {
		table = fields[0]
	}
	return strings.Trim(table, "`\"")
}

func primaryKey(stmt *gorm.Statement) string {
	if stmt.Schema != nil && stmt.Schema.PrioritizedPrimaryField != nil {
		return stmt.Schema.PrioritizedPrimaryField.DBName
	}
	return "id"
}

// modelIDs reads the primary keys of the model the statement was given
// (db.Model(&user).Update...), which GORM turns into a condition only later.
func modelIDs(stmt *gorm.Statement) []any {
	if stmt.Schema == nil || stmt.Schema.PrioritizedPrimaryField == nil || stmt.Model == nil {
		return nil
	}
	// The model, not ReflectValue: for Updates(map) GORM points ReflectValue
	// at the model only in a later callback.
	model := reflect.Indirect(reflect.ValueOf(stmt.Model))
	field := stmt.Schema.PrioritizedPrimaryField
	ctx := stmtContext(stmt)

	var ids []any
	collect := func(value reflect.Value) {
		value = reflect.Indirect(value)
		if value.Kind() != reflect.Struct || value.Type() != stmt.Schema.ModelType {
			return
		}
		if id, zero := field.ValueOf(ctx, value); !zero {
			ids = append(ids, id)
		}
	}
	switch model.Kind() {
	case reflect.Slice, reflect.Array:
		for i := 0; i < model.Len(); i++ {
			collect(model.Index(i))
		}
	default:
		collect(model)
	}
	return ids
}

// createdIDs reads the keys of the rows a create inserted: from the model,
// or from the map GORM fills back ("@id") when the write had no model.
func createdIDs(stmt *gorm.Statement) []any {
	if ids := modelIDs(stmt); len(ids) > 0 {
		return ids
	}
	var ids []any
	fromMap := func(row map[string]any) {
		for _, name := range []string{"@id", primaryKey(stmt)} {
			if id, ok := row[name]; ok && id != nil {
				ids = append(ids, id)
				return
			}
		}
	}
	switch dest := stmt.Dest.(type) {
	case map[string]any:
		fromMap(dest)
	case *map[string]any:
		fromMap(*dest)
	case []map[string]any:
		for _, row := range dest {
			fromMap(row)
		}
	case *[]map[string]any:
		for _, row := range *dest {
			fromMap(row)
		}
	}
	return ids
}

func stmtContext(stmt *gorm.Statement) context.Context {
	if stmt.Context != nil {
		return stmt.Context
	}
	return context.Background()
}
