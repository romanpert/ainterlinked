package bus

import (
	"context"
	"time"
)

// InBatchesOf makes erasures go a few rows at a time.
func InBatchesOf(n int) { eraseBatch = n }

// ForgetInBatchesOf does the same with what is past its time.
func ForgetInBatchesOf(n int) (back func()) {
	was := oldBatch
	oldBatch = n
	return func() { oldBatch = was }
}

// RefusalsWait sets how long a refusal waits to be on record.
func RefusalsWait(d time.Duration) (back func()) {
	was := refusalWait
	refusalWait = d
	return func() { refusalWait = was }
}

// HoldWriter keeps an organization's only turn to write.
func (b *Bus) HoldWriter(ctx context.Context, org string) (leave func(), err error) {
	return b.gate.enter(ctx, org, "otra persona", writing)
}

// What each column holds of a person, and the tables emptied with their
// organization, for the test that compares them with the database.
var (
	Holds     = holds
	OrgTables = orgTables
)

// EraseNoted does one erasure of the ledger, as background work does.
func (b *Bus) EraseNoted(ctx context.Context, x PastPerson) error {
	_, err := b.eraseNoted(ctx, x)
	return err
}
