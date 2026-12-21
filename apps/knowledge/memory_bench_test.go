package knowledge

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"hanzo.ai/cloud/sdk/memproof"
)

func BenchmarkSQLiteCommitAndMLDSA65AuditAppend(b *testing.B) {
	dbPath := filepath.Join(b.TempDir(), "bench-knowledge.db")
	db, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		b.Fatal(err)
	}
	st, err := openStore(db)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = st.Close() })

	signer, err := memproof.NewSigner([]byte("bench-sqlite-mldsa65"))
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _, err := st.writeCommit(ctx, commitWrite{
			MemoryID:      "mem-bench-tx",
			ChangeType:    memproof.ChangeUpdate,
			Title:         "Benchmark Revision",
			Content:       fmt.Sprintf("Deterministic commit revision %d signed with ML-DSA-65.", i+1),
			Metadata:      `{"bench":true}`,
			Actor:         "bench-agent",
			AuditRequired: true,
		}, signer)
		if err != nil {
			b.Fatal(err)
		}
	}
}
