package api

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/robsonek/simple-panel/internal/ident"
)

func TestTheKindOfADatabase(t *testing.T) {
	for text, want := range map[string]DatabaseKind{
		`{"Name": "shop", "User": "shop"}`:                       MariaDB,
		`{"Name": "shop", "User": "shop", "Kind": ""}`:           MariaDB,
		`{"Name": "shop", "User": "shop", "Kind": "postgresql"}`: PostgreSQL,
	} {
		var db Database
		if err := json.Unmarshal([]byte(text), &db); err != nil || db.Kind != want {
			t.Errorf("%s: %q, %v", text, db.Kind, err)
		}
	}
	for _, kind := range []string{`"mysql"`, `"mariadb"`, `"PostgreSQL"`, `"postgresql "`, `1`, `{}`} {
		if err := json.Unmarshal([]byte(`{"Name": "shop", "User": "shop", "Kind": `+kind+`}`), new(DBCreate)); err == nil {
			t.Errorf("the kind %s is accepted", kind)
		}
	}
	name, err := ident.ParseDBName("shop")
	if err != nil {
		t.Fatal(err)
	}
	for kind, word := range map[DatabaseKind]string{MariaDB: "MariaDB", PostgreSQL: "PostgreSQL"} {
		for _, value := range []any{Database{Name: name, User: name, Kind: kind}, DBCreate{Site: names(t, "a.test")[0], Name: name, User: name, Kind: kind}} {
			data, err := json.Marshal(value)
			if err != nil || strings.Contains(string(data), "Kind") != (kind == PostgreSQL) || kind.String() != word {
				t.Errorf("%s: %s, %v", kind, data, err)
			}
		}
	}
}

func TestNamesThatPostgresReserves(t *testing.T) {
	name := func(s string) ident.DBName {
		n, err := ident.ParseDBName(s)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, s := range []string{"postgres", "template0", "template1", "none", "pg_", "pg_monitor", "pg_shop"} {
		for _, r := range []DBCreate{{Name: name(s), User: name("shop")}, {Name: name("shop"), User: name(s)}} {
			if err := r.Check(); err != nil {
				t.Errorf("MariaDB refuses %s: %v", s, err)
			}
			r.Kind = PostgreSQL
			var invalid *ident.Invalid
			if err := r.Check(); !errors.As(err, &invalid) || invalid.Error() != `invalid database name "`+s+`": this name is reserved by the database server` {
				t.Errorf("PostgreSQL, %s: %v", s, err)
			}
		}
	}
	// Words of SQL and of its configuration are names like others, because they are always written in quotation marks.
	for _, s := range []string{"shop", "pgshop", "pg", "all", "sameuser", "replication", "user", "order", "template2"} {
		if err := (DBCreate{Name: name(s), User: name(s), Kind: PostgreSQL}).Check(); err != nil {
			t.Errorf("PostgreSQL refuses %s: %v", s, err)
		}
	}
}
