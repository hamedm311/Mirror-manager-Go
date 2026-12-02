package config

import (
	"testing"
	"time"
)

func TestParseSchedule(t *testing.T) {
	tests := []struct {
		expr    string
		wantErr bool
	}{
		{"10 */6 * * *", false},
		{"0 0,12 * * *", false},
		{"30 3,15 * * 1-5", false},
		{"0 4 * * 7", false},   // Sunday as 7
		{"0 4 * * 5-7", false}, // range ending in 7
		{"0 4 * * SUN", false},
		{"0 4 * * 0,7", false},
		{"* * * *", true},     // 4 fields
		{"0 0 * * * *", true}, // 6 fields (seconds)
		{"@daily", true},
		{"@every 1h", true},
		{"TZ=UTC 0 0 * * *", true},
		{"61 * * * *", true},
		{"0 25 * * *", true},
		{"0 0 * * 8", true},
		{"0 0 * * 7-5", true},
		{"", true},
	}
	for _, tt := range tests {
		_, err := ParseSchedule(tt.expr)
		if (err != nil) != tt.wantErr {
			t.Errorf("ParseSchedule(%q) err=%v wantErr=%v", tt.expr, err, tt.wantErr)
		}
	}
}

func TestScheduleSundaySeven(t *testing.T) {
	s, err := ParseSchedule("0 4 * * 5-7")
	if err != nil {
		t.Fatal(err)
	}
	// 2026-01-05 is a Monday; fires on Fri 9th, Sat 10th, Sun 11th.
	at := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	var got []time.Weekday
	for i := 0; i < 3; i++ {
		at = s.Next(at)
		got = append(got, at.Weekday())
	}
	want := []time.Weekday{time.Friday, time.Saturday, time.Sunday}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("fires on %v, want %v", got, want)
		}
	}
	if at.Location() != time.UTC || at.Hour() != 4 {
		t.Errorf("fire time %v not 04:00 UTC", at)
	}
}

func TestSchedulePeriod(t *testing.T) {
	tests := []struct {
		expr string
		want time.Duration
	}{
		{"10 */6 * * *", 6 * time.Hour},
		{"7 */12 * * *", 12 * time.Hour},
		{"0 1,13 * * *", 12 * time.Hour},
		{"0 3 * * *", 24 * time.Hour},
		{"0 3 * * 1", 7 * 24 * time.Hour},
		{"0 0,20 * * *", 20 * time.Hour},
	}
	for _, tt := range tests {
		got, err := SchedulePeriod(tt.expr)
		if err != nil || got != tt.want {
			t.Errorf("SchedulePeriod(%q) = %v, %v; want %v", tt.expr, got, err, tt.want)
		}
	}
	if _, err := SchedulePeriod("0 0 30 2 *"); err == nil {
		t.Error("Feb 30 schedule: want error (never fires)")
	}
}
