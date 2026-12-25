package gitlab

import (
	"strings"
	"testing"
	"time"
)

// A labelled merge request whose required job failed leaves the queue in the tick that reads
// it: the label comes off and a comment names the job. The other merge request is batched.
func TestFailedRequiredJobLeavesQueue(t *testing.T) {
	s := tickProject(t)
	s.fake.set("GET /pipelines/2/jobs", list{object{"name": "lint", "status": "failed"}})
	c := s.client()
	if _, err := c.queue().Tick(t.Context(), start.Add(time.Minute)); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if !removedQueueLabel(s.fake.bodies["PUT /merge_requests/2"]) {
		t.Errorf("label kept: %v", s.fake.bodies["PUT /merge_requests/2"])
	}
	note, _ := s.fake.bodies["POST /merge_requests/2/notes"]["body"].(string)
	if !strings.Contains(note, "required check lint concluded failed") {
		t.Errorf("comment %q does not name the failed job", note)
	}
	if removedQueueLabel(s.fake.bodies["PUT /merge_requests/1"]) || c.builds != 1 {
		t.Errorf("the passing merge request was not batched: builds %d, %v", c.builds, s.fake.bodies["PUT /merge_requests/1"])
	}
}
