//go:build contract

package s3

import (
	"os"
	"slices"
	"testing"

	"github.com/millstonehq/mergequeue/internal/contract"
)

func TestContractStore(t *testing.T) {
	t.Parallel()
	contract.Env(t, "MQ_S3_BUCKET", "MQ_S3_ENDPOINT", "AWS_REGION", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY")
	ctx := t.Context()
	s, err := Open(ctx, os.Getenv("MQ_S3_BUCKET"), "contract/store", os.Getenv("AWS_REGION"), os.Getenv("MQ_S3_ENDPOINT"), true)
	contract.Check(t, err)
	// Reuse one object without requiring delete permission.
	want := contract.Key()
	contract.Check(t, s.Put(ctx, "report", []byte(want)))
	keys, err := s.List(ctx, "")
	contract.Check(t, err)
	if !slices.Equal(keys, []string{"report"}) {
		t.Fatalf("listed %v", keys)
	}
	data, ok, err := s.Get(ctx, "report")
	contract.Check(t, err)
	if !ok || string(data) != want {
		t.Fatalf("Get returned %q, found %v", data, ok)
	}
}
