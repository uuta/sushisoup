package sushisoup

import (
	"cmp"
	"embed"
	"io/fs"
	"slices"
	"strconv"
	"strings"
)

//go:embed app/db/*.up.sql app/provider_tips/*.txt
var assets embed.FS

// ProviderTips reads the bundled tips for a supported engine.
func ProviderTips(engine string) ([]byte, error) {
	return assets.ReadFile("app/provider_tips/" + engine + ".txt")
}

type Migration struct {
	Version int
	Name    string
	SQL     string
}

func migrationVersion(name string) int {
	version, err := strconv.Atoi(strings.SplitN(name, "_", 2)[0])
	if err != nil {
		panic(err)
	}
	return version
}

func migrationFiles() []fs.DirEntry {
	entries, err := assets.ReadDir("app/db")
	if err != nil {
		panic(err)
	}
	return entries
}

// Migrations returns the bundled up migrations in increasing version order.
func Migrations() []Migration {
	entries := migrationFiles()
	result := make([]Migration, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		sql, err := assets.ReadFile("app/db/" + name)
		if err != nil {
			panic(err)
		}
		result = append(result, Migration{Version: migrationVersion(name), Name: name, SQL: string(sql)})
	}
	slices.SortFunc(result, func(a, b Migration) int { return cmp.Compare(a.Version, b.Version) })
	return result
}

func ExpectedSchemaVersion() int {
	version := 0
	for _, entry := range migrationFiles() {
		version = max(version, migrationVersion(entry.Name()))
	}
	return version
}
