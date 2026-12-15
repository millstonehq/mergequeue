package gitlabapi

import (
	"slices"
	"testing"
)

func TestRequiredJobs(t *testing.T) {
	for _, tc := range []struct {
		name              string
		jobs, want        []string
		complete, invalid bool
	}{
		{"exact", []string{"unit", "unit docs"}, []string{"unit"}, true, false},
		{"shards", []string{"unit 2/2", "unit 1/2", "unit docs 1/2"}, []string{"unit 1/2", "unit 2/2"}, true, false},
		{"missing", []string{"unit 2/2"}, []string{"unit 2/2"}, false, false},
		{"index outside group", []string{"unit 3/2"}, nil, false, true},
		{"duplicate spelling", []string{"unit 1/2", "unit 01/2"}, nil, false, true},
		{"mixed counts", []string{"unit 1/2", "unit 2/3"}, nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobs := map[string]bool{}
			for _, name := range tc.jobs {
				jobs[name] = true
			}
			got, complete, err := RequiredJobs("unit", jobs)
			if !slices.Equal(got, tc.want) || complete != tc.complete || (err != nil) != tc.invalid {
				t.Fatalf("RequiredJobs(%v) = %v, complete=%t, err=%v", tc.jobs, got, complete, err)
			}
		})
	}
}
