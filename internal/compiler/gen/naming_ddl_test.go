//go:build cgo

package gen

import (
	"reflect"
	"strings"
	"testing"

	"github.com/gombit-dev/gombit-forge/internal/spec"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// TestRawModeDefaultDDL runs the generated raw-mode tag through a real GORM
// migrator and asserts the DEFAULT clause SQLite emits. This is the DDL-level
// check the tag parser cannot provide: GORM splices the raw value into the
// CREATE TABLE statement, so a missing apostrophe escape produces invalid SQL.
func TestRawModeDefaultDDL(t *testing.T) {
	for _, v := range []string{"Rock 'n' roll (live)", "a'||upper('b')||'c"} {
		t.Run(v, func(t *testing.T) {
			f := withDefault(field("Note", "note", spec.TypeString), v)
			g := oneResourceGraph(t, "Doc", "docs", f)

			files, err := Models(g)
			if err != nil {
				t.Fatalf("Models: %v", err)
			}
			tag := extractGormTag(t, string(files[0].Content), "Note")
			model := reflect.New(reflect.StructOf([]reflect.StructField{{
				Name: "Note",
				Type: reflect.TypeOf(""),
				Tag:  reflect.StructTag(`gorm:"` + tag + `"`),
			}})).Interface()

			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
			if err != nil {
				t.Fatalf("gorm.Open: %v", err)
			}
			if err := db.Table("docs").AutoMigrate(model); err != nil {
				t.Fatalf("AutoMigrate: %v (tag %q)", err, tag)
			}

			var ddl string
			if err := db.Raw("SELECT sql FROM sqlite_master WHERE type='table' AND name='docs'").Scan(&ddl).Error; err != nil {
				t.Fatalf("read DDL: %v", err)
			}
			want := "DEFAULT '" + strings.ReplaceAll(v, "'", "''") + "'"
			if !strings.Contains(ddl, want) {
				t.Errorf("DDL %q does not contain %q", ddl, want)
			}
			if err := db.Exec("INSERT INTO docs DEFAULT VALUES").Error; err != nil {
				t.Fatalf("insert default row: %v", err)
			}
			var got string
			if err := db.Raw("SELECT note FROM docs LIMIT 1").Scan(&got).Error; err != nil {
				t.Fatalf("read stored default: %v", err)
			}
			if got != v {
				t.Errorf("stored default = %q, want %q", got, v)
			}
		})
	}
}

// TestNormalModeDefaultDDL is the other half: a value without both parentheses
// is a parsed literal, so GORM trims the tag quotes and the dialect escapes the
// apostrophe when it writes the DDL.
func TestNormalModeDefaultDDL(t *testing.T) {
	v := "it's"
	f := withDefault(field("Note", "note", spec.TypeString), v)
	g := oneResourceGraph(t, "Doc", "docs", f)

	files, err := Models(g)
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	tag := extractGormTag(t, string(files[0].Content), "Note")
	model := reflect.New(reflect.StructOf([]reflect.StructField{{
		Name: "Note",
		Type: reflect.TypeOf(""),
		Tag:  reflect.StructTag(`gorm:"` + tag + `"`),
	}})).Interface()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("gorm.Open: %v", err)
	}
	if err := db.Table("docs").AutoMigrate(model); err != nil {
		t.Fatalf("AutoMigrate: %v (tag %q)", err, tag)
	}

	var ddl string
	if err := db.Raw("SELECT sql FROM sqlite_master WHERE type='table' AND name='docs'").Scan(&ddl).Error; err != nil {
		t.Fatalf("read DDL: %v", err)
	}
	if !strings.Contains(ddl, "DEFAULT") || !strings.Contains(ddl, "it's") {
		t.Errorf("DDL %q does not carry the default", ddl)
	}
	if err := db.Exec("INSERT INTO docs DEFAULT VALUES").Error; err != nil {
		t.Fatalf("insert default row: %v", err)
	}
	var got string
	if err := db.Raw("SELECT note FROM docs LIMIT 1").Scan(&got).Error; err != nil {
		t.Fatalf("read stored default: %v", err)
	}
	if got != v {
		t.Errorf("stored default = %q, want %q", got, v)
	}
}
