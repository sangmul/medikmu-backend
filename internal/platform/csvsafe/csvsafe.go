// Package csvsafe makes text safe to put in a CSV cell that a spreadsheet will open: a cell that starts with a formula
// character is prefixed with an apostrophe so it is shown as text and never run (CSV injection).
package csvsafe

import "strings"

// Cell returns s, prefixed with an apostrophe when its first character would make a spreadsheet read it as a formula.
func Cell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}
