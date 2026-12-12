// Package store is the interface to the object store holding reports, plans, slot results,
// verdicts and decisions.
package store

import "context"

// Store reads and writes whole objects by key. Get returns ok=false for a missing key.
type Store interface {
	Get(ctx context.Context, key string) (data []byte, ok bool, err error)
	Put(ctx context.Context, key string, data []byte) error
	List(ctx context.Context, prefix string) ([]string, error)
}

// Keys used by mq, relative to the configured prefix.
const (
	// ReportPrefix + "<run>/<attempt>/<job>/" holds a job's JUnit files and report.json.
	ReportPrefix = "reports/"
	// RunPrefix + "<batch key>/" holds plan.json, slot-<k>.json and verdict.json.
	RunPrefix = "runs/"
	// DecisionPrefix + "<batch key>.json" holds the batch's Decision.
	DecisionPrefix = "decisions/"
	// BaseFailsPrefix + "<base sha>.json" marks a base-fails decision on that base.
	BaseFailsPrefix = "base-fails/"
)
