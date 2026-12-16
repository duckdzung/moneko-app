package domain

import (
	"regexp"
	"time"
)

var datePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// ValidDate mirrors validDate: ISO YYYY-MM-DD, a real calendar date, year not 0000.
func ValidDate(date string) bool {
	if !datePattern.MatchString(date) || len(date) != 10 || date[:4] == "0000" {
		return false
	}
	t, err := time.Parse("2006-01-02", date)
	return err == nil && t.Format("2006-01-02") == date
}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:._-]*$`)

// ValidID mirrors the client id rule: 1–200 chars, ASCII-safe, not a reserved property name.
func ValidID(id string) bool {
	switch id {
	case "constructor", "prototype", "__proto__":
		return false
	}
	return len(id) >= 1 && len(id) <= 200 && idPattern.MatchString(id)
}

// ValidRef is an id or the empty string (client `ref`).
func ValidRef(id string) bool { return id == "" || ValidID(id) }
