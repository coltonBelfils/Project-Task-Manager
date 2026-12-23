package db

import (
	"path/filepath"
	"testing"
)

// PTM-982: migration 049 keeps every machine with what it can do, and every address with when
// ptm-link connected from it or was declined there.
func TestMigration049KeepsMachinesAndAddresses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre049.db")
	conn := openRawAt(t, path, 48)
	mustExec(t, conn, `INSERT INTO machine_capabilities(owner_id, machine, os, arch, adapters_json, providers_json, repos_json,
		max_concurrency, dispatch_enabled, updated_at, disconnected_at) VALUES
		(1, 'mac', 'darwin', 'arm64', '["t3"]', '["claude"]', '["/r"]', 4, 1, 'then', 'later'),
		(1, 'pi', 'linux', 'arm64', '[]', '[]', '[]', 1, 0, 'then', '')`)
	mustExec(t, conn, `INSERT INTO link_devices(owner_id, addr, linked_at, noticed_at, declined_at) VALUES
		(1, '192.0.2.1', 'linked', 'noticed', NULL), (1, '192.0.2.2', NULL, NULL, 'declined'), (1, '192.0.2.3', 'linked', NULL, 'declined')`)
	_ = conn.Close()

	conn, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for query, want := range map[string]string{
		`SELECT group_concat(concat_ws(' ', name, os, arch, adapters_json, providers_json, repos_json, max_concurrency, dispatch_enabled,
			updated_at, '[' || disconnected_at || ']'), '; ' ORDER BY name) FROM machines WHERE owner_id = 1`: `mac darwin arm64 ["t3"] ["claude"] ["/r"] 4 1 then [later]; pi linux arm64 [] [] [] 1 0 then []`,
		`SELECT group_concat(concat_ws(' ', addr, '[' || machine || ']', '[' || linked_at || ']', '[' || declined_at || ']'), '; ' ORDER BY addr)
			FROM machine_addresses WHERE owner_id = 1`: `192.0.2.1 [] [linked] []; 192.0.2.2 [] [] [declined]; 192.0.2.3 [] [linked] [declined]`,
		`SELECT COUNT(*) FROM sqlite_master WHERE name IN ('machine_capabilities', 'link_devices')`: `0`,
	} {
		var got string
		if err := conn.QueryRow(query).Scan(&got); err != nil || got != want {
			t.Errorf("got  %q %v\nwant %q", got, err, want)
		}
	}
}
