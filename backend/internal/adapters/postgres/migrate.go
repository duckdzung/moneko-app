package postgres

import (
	"embed"
	"io/fs"
	"sort"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

type migration struct {
	name string
	sql  string
}

// migrationFiles holds the versioned schema in lexical order.
var migrationFiles = func() []migration {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		panic("postgres: read migrations: " + err.Error())
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	out := make([]migration, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		body, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			panic("postgres: read migration: " + err.Error())
		}
		out = append(out, migration{name: name, sql: string(body)})
	}
	return out
}()
