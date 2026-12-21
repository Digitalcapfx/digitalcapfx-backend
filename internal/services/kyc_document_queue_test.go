package services

import "testing"

func TestShouldQueueAfterDocument(t *testing.T) {
	cases := []struct {
		status string
		intake bool
		want   bool
	}{
		{"pending", false, false}, // document alone, no intake: not reviewable
		{"", false, false},
		{"pending", true, true},   // complete file: goes to the review queue
		{"rejected", true, true},  // re-submission after a rejection
		{"approved", true, false}, // never downgrade a decided customer
		{"under_review", true, false},
		{"processing", true, false},
		{"submitted", true, false}, // already queued
	}
	for _, c := range cases {
		if got := shouldQueueAfterDocument(c.status, c.intake); got != c.want {
			t.Errorf("shouldQueueAfterDocument(%q, %v) = %v, want %v", c.status, c.intake, got, c.want)
		}
	}
}
