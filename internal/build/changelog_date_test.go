package build

import "testing"

func TestParseChangelogDate(t *testing.T) {
	for date, want := range map[string]int64{
		"Thu, 01 Jan 1970 00:00:00 +0000": 0,
		"Mon,  2 Dec 2024 10:00:00 +0100": 1733130000,
	} {
		got, err := parseChangelogDate(date)
		if err != nil || got != want {
			t.Errorf("parseChangelogDate(%q) = %d, %v; want %d", date, got, err, want)
		}
	}
	if _, err := parseChangelogDate("not a date"); err == nil {
		t.Error("want error for malformed date")
	}
}
