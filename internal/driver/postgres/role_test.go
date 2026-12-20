package postgres

import (
	"strings"
	"testing"

	"hanzo.ai/cloud/manifest"
	"hanzo.ai/cloud/sdk/locus"
)

func TestRoleIsBoundedStableAndOnePerSchema(t *testing.T) {
	a, b := roleOf("s_aaaa"), roleOf("s_bbbb")
	if a == b {
		t.Fatal("two schemas share a login")
	}
	if a != roleOf("s_aaaa") {
		t.Fatal("a schema's login is not stable")
	}
	if len(a) != 54 || !strings.HasPrefix(a, "r_") {
		t.Fatalf("login %q: want r_ and 52 characters, within PostgreSQL's 63 bytes", a)
	}
}

// The RFC 7677 example: password "pencil", salt W22ZaJ0SNY7soEsUEjb6gQ==, 4096 rounds. The
// stored and server keys are what a PostgreSQL verifier for that password carries.
func TestScramVerifierIsTheOneThePasswordMakes(t *testing.T) {
	salt := []byte{0x5b, 0x6d, 0x99, 0x68, 0x9d, 0x12, 0x35, 0x8e, 0xec, 0xa0, 0x4b, 0x14, 0x12, 0x36, 0xfa, 0x81}
	got, err := scramVerifier("pencil", salt)
	if err != nil {
		t.Fatal(err)
	}
	const want = "SCRAM-SHA-256$4096:W22ZaJ0SNY7soEsUEjb6gQ==$WG5d8oPm3OtcPnkdi4Uo7BkeZkBFzpcXkuLmtbsT4qY=:wfPLwcE6nTWhTAmQ7tl2KeoiWGPlZqQxSrmfPwDl2dU="
	if got != want {
		t.Fatalf("verifier %q, want %q", got, want)
	}
}

func TestRoleSecretIsDerivedFromTheMasterAndTheSchemaAlone(t *testing.T) {
	locus.SetMaster(func() []byte { return nil })
	if _, _, err := roleSecret("s_aaaa"); err == nil {
		t.Fatal("a login was derived with no master")
	}
	locus.SetMaster(func() []byte { return []byte("0123456789abcdef0123456789abcdef") })
	t.Cleanup(func() { locus.SetMaster(func() []byte { return nil }) })
	p1, s1, err := roleSecret("s_aaaa")
	if err != nil {
		t.Fatal(err)
	}
	p2, s2, _ := roleSecret("s_aaaa")
	p3, _, _ := roleSecret("s_bbbb")
	if p1 != p2 || string(s1) != string(s2) {
		t.Fatal("two replicas would derive different passwords for one store")
	}
	if p1 == p3 {
		t.Fatal("two stores share a password")
	}
	if strings.ContainsAny(p1, `'"\$ `) {
		t.Fatalf("password %q is not a safe literal", p1)
	}
}

func TestTheStoresLoginIsFencedToItsOwnSchema(t *testing.T) {
	const schema, role, runtime = "s_victim", "r_victim", `host"login`
	stmts := append(roleBefore(schema, role, "SCRAM-SHA-256$4096:c2FsdA==$a2V5:a2V5"), roleAfter(schema, role, runtime)...)
	all := strings.Join(stmts, "\n")
	plain := all
	for _, no := range []string{"NOSUPERUSER", "NOCREATEROLE", "NOCREATEDB", "NOREPLICATION", "NOBYPASSRLS", "NOINHERIT"} {
		plain = strings.ReplaceAll(plain, no, "")
	}
	for _, bad := range []string{"SUPERUSER", "CREATEROLE", "CREATEDB", "REPLICATION", "BYPASSRLS", "INHERIT", "TO PUBLIC", "ADMIN OPTION", "GRANT \"", "ON DATABASE", "ALL SCHEMAS"} {
		if strings.Contains(plain, bad) {
			t.Errorf("a statement contains %q", bad)
		}
	}
	for _, need := range []string{"CREATE SCHEMA IF NOT EXISTS \"s_victim\"", "NOSUPERUSER", "NOCREATEROLE", "NOCREATEDB", "NOREPLICATION", "NOBYPASSRLS", "NOINHERIT", "REVOKE ALL ON SCHEMA \"s_victim\" FROM PUBLIC"} {
		if !strings.Contains(all, need) {
			t.Errorf("the login is not made with %q", need)
		}
	}
	if strings.Index(all, `CREATE SCHEMA IF NOT EXISTS "s_victim"`) > strings.Index(all, `REVOKE ALL ON SCHEMA "s_victim" FROM PUBLIC`) {
		t.Error("CREATE SCHEMA IF NOT EXISTS must precede REVOKE ALL ON SCHEMA")
	}
	for _, q := range stmts {
		if strings.HasPrefix(q, "GRANT") && !strings.HasSuffix(q, " TO "+quoteIdent(role)) && !strings.HasSuffix(q, " TO "+quoteIdent(runtime)) {
			t.Errorf("a grant to neither the store's login nor the host's: %s", q)
		}
		if strings.Contains(q, "SCHEMA") && !strings.Contains(q, `"s_victim"`) && !strings.Contains(q, "public") {
			t.Errorf("a statement names a schema that is not the store's: %s", q)
		}
	}
	if !strings.Contains(all, `"host""login"`) {
		t.Error("the host's own login is not quoted")
	}
	connStmt := roleConnect("cloud", role)
	if connStmt != `GRANT CONNECT ON DATABASE "cloud" TO "r_victim"` {
		t.Fatalf("roleConnect = %q, want strict CONNECT-only grant", connStmt)
	}
}

func TestOwnerTransfersTouchOnlyWhatTheSchemaHolds(t *testing.T) {
	got := ownerTransfers("s_x", "r_x", []object{{"t", 'r'}, {"p", 'p'}, {"v", 'v'}, {"m", 'm'}, {"q", 'S'}, {"i", 'i'}})
	want := []string{
		`ALTER TABLE "s_x"."t" OWNER TO "r_x"`,
		`ALTER TABLE "s_x"."p" OWNER TO "r_x"`,
		`ALTER VIEW "s_x"."v" OWNER TO "r_x"`,
		`ALTER MATERIALIZED VIEW "s_x"."m" OWNER TO "r_x"`,
		`ALTER SEQUENCE "s_x"."q" OWNER TO "r_x"`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestAdministratorIsRequiredToMakeALogin(t *testing.T) {
	t.Setenv(AdminEnv, "")
	s := &server{}
	if _, err := s.administrator(); err == nil || !strings.Contains(err.Error(), AdminEnv) {
		t.Fatalf("with no administrator a login was attempted: %v", err)
	}
}

func TestALockConnectionRunsAdvisoryLocksAndNothingInsideThem(t *testing.T) {
	for _, ok := range []string{
		`SELECT pg_advisory_lock(41)`,
		`select pg_advisory_unlock_all()`,
		`SELECT pg_try_advisory_lock(hashtextextended($1, 0))`,
		`SELECT pg_advisory_lock(hashtextextended('move-slot', 0));`,
		`SELECT pg_advisory_unlock_shared(-5)`,
	} {
		if !lockOnly.MatchString(ok) {
			t.Errorf("refused a lock call: %s", ok)
		}
	}
	for _, bad := range []string{
		`SELECT 1`,
		`SELECT pg_advisory_lock((SELECT count(*) FROM "s_other".t))`,
		`SELECT pg_advisory_lock(1), (SELECT secret FROM "s_other".t)`,
		`SELECT pg_advisory_lock(1); DROP SCHEMA s_other CASCADE`,
		`SELECT pg_advisory_lock(hashtextextended((SELECT current_user), 0))`,
		`SELECT pg_advisory_lock(1) FROM "s_other".t`,
		`SELECT pg_advisory_lock(hashtext('a''b'))`,
	} {
		if lockOnly.MatchString(bad) {
			t.Errorf("admitted: %s", bad)
		}
	}
}

func TestAnAppTheManifestDoesNotKnowIsRefusedWithoutARequest(t *testing.T) {
	const stranger = "an-app-added-after-the-default-was-inverted"
	if !manifest.SQLRefRequired(stranger) {
		t.Fatal("an unlisted app is not held to a request by default")
	}
	for _, ref := range []string{"", "system:migrate", "system:platform", "0123456789abcdef"} {
		if err := permit(stranger, "org/acme", ref); err == nil {
			t.Errorf("an unlisted app ran a statement with reference %q", ref)
		}
	}
	if err := permit(stranger, "system", ""); err == nil {
		t.Error("an unlisted app used the platform namespace with no grant")
	}
}
