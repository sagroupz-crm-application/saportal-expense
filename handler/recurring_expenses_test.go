package handler

import (
	"testing"
	"time"
)

func TestAdvanceRecurrenceDate(t *testing.T) {
	start := time.Date(2026, time.January, 31, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		frequency string
		interval  int
		want      string
	}{
		{"daily", 2, "2026-02-02"},
		{"weekly", 1, "2026-02-07"},
		{"monthly", 1, "2026-02-28"},
		{"yearly", 1, "2027-01-31"},
	}
	for _, test := range cases {
		if got := advanceRecurrenceDate(start, start, test.frequency, test.interval).Format("2006-01-02"); got != test.want {
			t.Errorf("%s = %s, want %s", test.frequency, got, test.want)
		}
	}

	march := advanceRecurrenceDate(start, start.AddDate(0, 0, 28), "monthly", 1)
	if got := march.Format("2006-01-02"); got != "2026-03-31" {
		t.Errorf("monthly anchor was not retained after a short month: got %s", got)
	}
	leapDay := time.Date(2024, time.February, 29, 0, 0, 0, 0, time.UTC)
	if got := advanceRecurrenceDate(leapDay, leapDay, "yearly", 1).Format("2006-01-02"); got != "2025-02-28" {
		t.Errorf("leap-day schedule = %s, want 2025-02-28", got)
	}
}

func TestNormalizeRecurrenceUsesStandaloneExpenseRules(t *testing.T) {
	req := recurrenceRequest{Name: "Monthly client parking", Frequency: "monthly", StartDate: "2026-12-01", Template: manualExpenseRequest{Type: "parking", Amount: 150, Purpose: "Client visit parking"}}
	if err := normalizeRecurrence(&req); err != nil {
		t.Fatalf("valid schedule rejected: %v", err)
	}
	if req.IntervalCount != 1 || req.Template.Currency != "INR" {
		t.Fatalf("defaults missing: %+v", req)
	}
	req.Template.Amount = 0
	if err := normalizeRecurrence(&req); err == nil {
		t.Fatal("invalid expense template should be rejected")
	}
}

func TestRecurrenceRejectsInvalidDatesAndFrequency(t *testing.T) {
	for _, req := range []recurrenceRequest{
		{Name: "Bad frequency", Frequency: "hourly", StartDate: "2026-12-01", Template: manualExpenseRequest{Type: "other", Amount: 1, Purpose: "Test"}},
		{Name: "Bad range", Frequency: "weekly", StartDate: "2026-12-10", EndDate: "2026-12-01", Template: manualExpenseRequest{Type: "other", Amount: 1, Purpose: "Test"}},
	} {
		if err := normalizeRecurrence(&req); err == nil {
			t.Fatalf("expected validation failure for %+v", req)
		}
	}
}
