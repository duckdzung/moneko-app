package auth

// Username limits, documented for the HTTP contract.
//
// A username is 3–32 characters, each ASCII [a-z0-9_]. Input is case
// normalized: ASCII 'A'–'Z' map to 'a'–'z'. Nothing is trimmed and no other
// character is mapped or folded, so non-ASCII letters, spaces, '-' and '.' are
// rejected. Register and login apply the same rule.
const (
	UsernameMinLength = 3
	UsernameMaxLength = 32
)

// NormalizeUsername lower-cases ASCII letters and validates the result.
// The input is used as given; it is never trimmed.
func NormalizeUsername(username string) (string, error) {
	if len(username) < UsernameMinLength || len(username) > UsernameMaxLength {
		return "", ErrInvalidUsername
	}
	normalized := []byte(username)
	for i, c := range normalized {
		switch {
		case c >= 'A' && c <= 'Z':
			normalized[i] = c + ('a' - 'A')
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '_':
		default:
			return "", ErrInvalidUsername
		}
	}
	return string(normalized), nil
}
