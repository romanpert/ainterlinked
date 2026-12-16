package bus

// InBatchesOf makes erasures go a few rows at a time.
func InBatchesOf(n int) { eraseBatch = n }

// What each column holds of a person, and the tables emptied with their
// organization, for the test that compares them with the database.
var (
	Holds     = holds
	OrgTables = orgTables
)
