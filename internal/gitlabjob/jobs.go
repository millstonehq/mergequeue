package gitlabjob

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var shard = regexp.MustCompile(`^(.+) ([0-9]+)/([0-9]+)$`)

// JobBase returns the job name before GitLab's parallel shard suffix.
func JobBase(name string) string {
	if m := shard.FindStringSubmatch(name); m != nil {
		return m[1]
	}
	return name
}

// RequiredJobs matches a whole job name or its parallel shards. The caller
// keys jobs by full name so a retry cannot count as a missing shard.
func RequiredJobs[T any](required string, jobs map[string]T) (names []string, complete bool, err error) {
	want := 0
	for name := range jobs {
		if !strings.HasPrefix(name, required) {
			continue
		}
		size := 1
		if name != required {
			m := shard.FindStringSubmatch(name)
			if m == nil || m[1] != required {
				continue
			}
			index, _ := strconv.Atoi(m[2])
			size, _ = strconv.Atoi(m[3])
			if index < 1 || index > size || strconv.Itoa(index) != m[2] || strconv.Itoa(size) != m[3] {
				return nil, false, fmt.Errorf("invalid parallel shard for required job %q", required)
			}
		}
		if want != 0 && want != size {
			return nil, false, fmt.Errorf("inconsistent parallel counts for required job %q", required)
		}
		want = size
		names = append(names, name)
	}
	slices.Sort(names)
	return names, want != 0 && len(names) == want, nil
}
