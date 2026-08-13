package tasks

// TaskFactory built the legacy block-polling and wallet-history-sync jobs. Both
// generations of those are deleted: canonical ingestion
// (internal/chainsync/**) names and owns its own tasks, and bounded history is
// internal/historybackfill's. The type stays because the composition root and
// the chain routes still pass it around, and because a chain that needs a
// process-wide task constructor has one place to put it.
type TaskFactory struct {
}

func NewTaskFactory() *TaskFactory {
	return &TaskFactory{}
}
