//go:build integration

package integration

import (
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
)

func TestWithParams_MySQL(t *testing.T) {
	for _, dsn := range []string{
		"u:p?w@tcp(h:3306)/db",
		"u:p?w@tcp(h:3306)/db?parseTime=true",
		"u:p?w@tcp(h:3306)/db?multiStatements=false&parseTime=true",
	} {
		got, err := withParams("mysql", dsn, "multiStatements=true&charset=gbk")
		if err != nil {
			t.Fatal(err)
		}
		before, err := mysql.ParseDSN(dsn)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := mysql.ParseDSN(got)
		if err != nil {
			t.Fatalf("%s: %v", got, err)
		}
		if !cfg.MultiStatements || cfg.Passwd != "p?w" || cfg.DBName != "db" || cfg.ParseTime != before.ParseTime {
			t.Errorf("withParams(%q) = %q", dsn, got)
		}
	}
}

func TestWithParams_Postgres(t *testing.T) {
	for _, dsn := range []string{
		"postgres://u:p%3Fw@h/db",
		"postgres://u:p%3Fw@h/db?sslmode=disable&client_encoding=UTF8",
		"host=h user=u password=p?w dbname=db",
		"host=h user=u password=p?w dbname=db client_encoding=UTF8",
	} {
		got, err := withParams("pgx", dsn, "client_encoding=GBK")
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := pgx.ParseConfig(got)
		if err != nil {
			t.Fatalf("%s: %v", got, err)
		}
		if cfg.RuntimeParams["client_encoding"] != "GBK" || cfg.Password != "p?w" || cfg.Host != "h" || cfg.Database != "db" {
			t.Errorf("withParams(%q) = %q", dsn, got)
		}
	}
}
