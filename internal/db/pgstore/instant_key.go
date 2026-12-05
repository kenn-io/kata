package pgstore

import "fmt"

// instantKeySQL turns a stored timestamp column into fixed-width UTC text,
// "YYYY-MM-DDTHH:MI:SS.fffffffff", that sorts by instant. Federation sync
// stores a peer's timestamp text as sent, in any layout parseStoredTime
// accepts: RFC3339 with any number of fractional digits and any offset, or a
// space-separated time with an optional numeric offset. The raw column
// therefore does not sort by time. Only the whole-second part goes through
// timestamptz; the fraction is kept as text, padded to nine digits, so no
// precision is lost. A time with no offset is UTC, as parseStoredTime reads
// it. alias and column are query-local identifiers supplied by this package,
// never user input.
func instantKeySQL(alias, column string) string {
	stamp := alias + "." + column
	zone := fmt.Sprintf(`(CASE WHEN right(%[1]s, 1) = 'Z' THEN 'Z' WHEN substr(%[1]s, length(%[1]s) - 5, 1) IN ('+', '-') THEN right(%[1]s, 6) ELSE '' END)`, stamp)
	whole := fmt.Sprintf(`to_char((substr(%[1]s, 1, 19) || CASE WHEN %[2]s = '' THEN 'Z' ELSE %[2]s END)::timestamptz AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS')`, stamp, zone)
	fraction := fmt.Sprintf(`(CASE WHEN substr(%[1]s, 20, 1) = '.' THEN substr(substr(%[1]s, 21, length(%[1]s) - 20 - length(%[2]s)) || '000000000', 1, 9) ELSE '000000000' END)`, stamp, zone)
	return "(" + whole + " || '.' || " + fraction + ")"
}
