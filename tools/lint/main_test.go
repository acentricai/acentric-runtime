package main

import "testing"

func TestModularDAGRules(t *testing.T) {
	cases := []struct {
		name   string
		pkg    string
		isTest bool
		imp    string
		ok     bool
	}{
		// protocol: leaf layer, stdlib only
		{"protocol stdlib", "internal/protocol", false, "encoding/json", true},
		{"protocol forbids kit", "internal/protocol", false, modulePrefix + "internal/kit", false},
		{"protocol forbids third-party", "internal/protocol", false, "golang.org/x/crypto/argon2", false},

		// kit: shared kernel (protocol + pure stdlib only)
		{"kit allows protocol", "internal/kit", false, modulePrefix + "internal/protocol", true},
		{"kit forbids core", "internal/kit", false, modulePrefix + "internal/core", false},
		{"kit forbids engine", "internal/kit", false, modulePrefix + "internal/engine", false},
		{"kit forbids providers", "internal/kit", false, modulePrefix + "internal/providers", false},
		{"kit forbids net/http", "internal/kit", false, "net/http", false},
		{"kit forbids database/sql", "internal/kit", false, "database/sql", false},
		{"kit forbids os/exec", "internal/kit", false, "os/exec", false},
		{"kit test allows net/http", "internal/kit", true, "net/http", true},

		// independent vertical modules: protocol + kit + self only
		{"providers root allows kit", "internal/providers", false, modulePrefix + "internal/kit", true},
		{"providers root allows protocol", "internal/providers", false, modulePrefix + "internal/protocol", true},
		{"providers root forbids net/http", "internal/providers", false, "net/http", false},
		{"providers subadapter allows providers root", "internal/providers/anthropic", false, modulePrefix + "internal/providers", true},
		{"providers subadapter allows net/http", "internal/providers/anthropic", false, "net/http", true},
		{"providers subadapter forbids core", "internal/providers/anthropic", false, modulePrefix + "internal/core", false},
		{"providers subadapter forbids engine", "internal/providers/anthropic", false, modulePrefix + "internal/engine", false},
		{"providers subadapter forbids machines", "internal/providers/anthropic", false, modulePrefix + "internal/machines", false},
		{"providers subadapter forbids store", "internal/providers/anthropic", false, modulePrefix + "internal/store/sqlstore", false},
		{"machines root forbids os/exec", "internal/machines", false, "os/exec", false},
		{"machines daemon allows os/exec", "internal/machines/daemon", false, "os/exec", true},
		{"machines forbids agents", "internal/machines", false, modulePrefix + "internal/agents", false},
		{"auth forbids providers", "internal/auth", false, modulePrefix + "internal/providers", false},
		{"auth allows kit", "internal/auth", false, modulePrefix + "internal/kit", true},
		{"executors workerd allows os/exec", "internal/executors/workerd", false, "os/exec", true},
		{"executors root forbids os/exec", "internal/executors", false, "os/exec", false},

		// substrate adapters (blob, bus): protocol + kit + self only (no core!)
		{"blob allows kit", "internal/blob", false, modulePrefix + "internal/kit", true},
		{"blob forbids core", "internal/blob", false, modulePrefix + "internal/core", false},
		{"bus allows kit", "internal/bus", false, modulePrefix + "internal/kit", true},
		{"bus forbids core", "internal/bus", false, modulePrefix + "internal/core", false},
		{"bus forbids blob", "internal/bus", false, modulePrefix + "internal/blob", false},

		// engine: central engine may import module root contracts, never concrete sub-adapters or store/server
		{"engine allows protocol", "internal/engine", false, modulePrefix + "internal/protocol", true},
		{"engine allows kit", "internal/engine", false, modulePrefix + "internal/kit", true},
		{"engine allows providers root", "internal/engine", false, modulePrefix + "internal/providers", true},
		{"engine allows machines root", "internal/engine", false, modulePrefix + "internal/machines", true},
		{"engine allows executors root", "internal/engine", false, modulePrefix + "internal/executors", true},
		{"engine forbids providers subadapter", "internal/engine", false, modulePrefix + "internal/providers/anthropic", false},
		{"engine forbids machines subadapter", "internal/engine", false, modulePrefix + "internal/machines/sandbox", false},
		{"engine forbids store", "internal/engine", false, modulePrefix + "internal/store/sqlstore", false},
		{"engine forbids server", "internal/engine", false, modulePrefix + "internal/server", false},
		{"engine forbids core", "internal/engine", false, modulePrefix + "internal/core", false},
		{"engine forbids net/http", "internal/engine/turns", false, "net/http", false},

		// store: implements module root Store interfaces, never server or concrete provider adapters
		{"store allows kit", "internal/store/sqlstore", false, modulePrefix + "internal/kit", true},
		{"store allows auth root", "internal/store/sqlstore", false, modulePrefix + "internal/auth", true},
		{"store allows providers root", "internal/store/sqlstore", false, modulePrefix + "internal/providers", true},
		{"store allows engine", "internal/store/sqlstore", false, modulePrefix + "internal/engine", true},
		{"store forbids providers subadapter", "internal/store/sqlstore", false, modulePrefix + "internal/providers/anthropic", false},
		{"store forbids server", "internal/store/sqlstore", false, modulePrefix + "internal/server", false},

		// server: depends on module root contracts and engine, never concrete sub-adapters or store
		{"server allows kit", "internal/server", false, modulePrefix + "internal/kit", true},
		{"server allows auth root", "internal/server", false, modulePrefix + "internal/auth", true},
		{"server allows engine", "internal/server", false, modulePrefix + "internal/engine", true},
		{"server forbids store", "internal/server", false, modulePrefix + "internal/store/sqlite", false},
		{"server forbids providers subadapter", "internal/server", false, modulePrefix + "internal/providers/openai", false},

		// runtime: composition root allowed to wire everything
		{"runtime allows store", "internal/runtime", false, modulePrefix + "internal/store/sqlite", true},
		{"runtime allows providers subadapter", "internal/runtime", false, modulePrefix + "internal/providers/anthropic", true},
		{"runtime allows engine", "internal/runtime", false, modulePrefix + "internal/engine", true},
		{"runtime allows server", "internal/runtime", false, modulePrefix + "internal/server", true},

		// ops (independent module) & backups (sqlite backup/upgrade layer)
		{"ops allows kit", "internal/ops", false, modulePrefix + "internal/kit", true},
		{"ops forbids core", "internal/ops", false, modulePrefix + "internal/core", false},
		{"ops forbids engine", "internal/ops", false, modulePrefix + "internal/engine", false},
		{"ops forbids server", "internal/ops", false, modulePrefix + "internal/server", false},
		{"ops forbids machines", "internal/ops", false, modulePrefix + "internal/machines", false},
		{"backups allows kit", "internal/backups", false, modulePrefix + "internal/kit", true},
		{"backups allows sqlite", "internal/backups", false, modulePrefix + "internal/store/sqlite", true},
		{"backups forbids core", "internal/backups", false, modulePrefix + "internal/core", false},
		{"backups forbids engine", "internal/backups", false, modulePrefix + "internal/engine", false},

		// transitional core (retired in Phase 8)
		{"core allows protocol", "internal/core", false, modulePrefix + "internal/protocol", true},
		{"core allows kit", "internal/core", false, modulePrefix + "internal/kit", true},
		{"core allows extracted module root", "internal/core", false, modulePrefix + "internal/auth", true},
		{"core allows ops root", "internal/core", false, modulePrefix + "internal/ops", true},
		{"core forbids extracted module subadapter", "internal/core", false, modulePrefix + "internal/providers/anthropic", false},
		{"core forbids store", "internal/core", false, modulePrefix + "internal/store", false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			reason := checkImportAllowed(c.pkg, c.isTest, c.imp)
			if (reason == "") != c.ok {
				t.Errorf("%s importing %s: allowed=%v, want %v (reason=%q)", c.pkg, c.imp, reason == "", c.ok, reason)
			}
		})
	}
}
