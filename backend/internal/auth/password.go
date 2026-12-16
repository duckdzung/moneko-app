package auth

import (
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// Password limits, documented for the HTTP contract.
//
// A password has at least 15 characters (runes, not bytes) and at most 1024
// bytes. It is used exactly as sent: never trimmed, normalized or folded, so
// leading/trailing spaces and any Unicode are allowed and significant.
const (
	PasswordMinRunes = 15
	PasswordMaxBytes = 1024
)

// Hash parameters. One exact option is accepted for both creation and
// verification: Argon2id version 19 (RFC 9106), the assessed low-memory first
// recommended option t=3, m=64 MiB, p=4, with a random 16-byte salt and a
// 32-byte output. The parser pins every value and every length, so a stored
// hash can never make this process spend more than this option allows.
const (
	hashAlgorithm  = "argon2id"
	hashVersion    = 19
	hashTime       = 3
	hashMemoryKiB  = 64 * 1024 // 64 MiB
	hashThreads    = 4
	hashSaltBytes  = 16
	hashKeyBytes   = 32
	hashParamCount = 3
	// hashParts counts "", algorithm, version, params, salt, key.
	hashParts = 6
	// hashMaxEncoded bounds the PHC string: 6 separators + fixed segments + two base64 values.
	hashMaxEncoded = 128
)

// hashParamsEncoded is the only parameter string ever produced or accepted.
var hashParamsEncoded = fmt.Sprintf("m=%d,t=%d,p=%d", hashMemoryKiB, hashTime, hashThreads)

var versionEncoded = "v=" + strconv.Itoa(hashVersion)

// ValidPassword reports whether a password is within the documented limits.
func ValidPassword(password string) bool {
	return len(password) <= PasswordMaxBytes && utf8.RuneCountInString(password) >= PasswordMinRunes
}

// hashPassword derives a PHC string from password and a fresh random salt.
// It allocates hashMemoryKiB KiB; callers hold a hash slot while it runs.
func hashPassword(password string, random randReader) (string, error) {
	salt := make([]byte, hashSaltBytes)
	// ReadFull: a source that fills partially must not yield a partly zero salt.
	if _, err := io.ReadFull(random, salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(password), salt, hashTime, hashMemoryKiB, hashThreads, hashKeyBytes)
	return encodePHC(salt, key), nil
}

// verifyPassword reports whether password matches a stored PHC string. It runs
// one Argon2id computation for every well-formed hash of the exact supported
// option, and compares in constant time. A malformed or unsupported hash
// returns false without deriving, which never happens for hashes this
// package created.
func verifyPassword(password, stored string) bool {
	salt, want, ok := decodePHC(stored)
	if !ok {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, hashTime, hashMemoryKiB, hashThreads, hashKeyBytes)
	return subtle.ConstantTimeCompare(got, want) == 1
}

// encodePHC renders the PHC string format with unpadded standard base64.
func encodePHC(salt, key []byte) string {
	return strings.Join([]string{
		"", hashAlgorithm, versionEncoded, hashParamsEncoded,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key),
	}, "$")
}

// decodePHC parses strictly: exact part count, algorithm, version, parameter
// names, order and values, salt and key lengths. Anything else is rejected
// before any memory is allocated for derivation.
func decodePHC(stored string) (salt, key []byte, ok bool) {
	if len(stored) == 0 || len(stored) > hashMaxEncoded {
		return nil, nil, false
	}
	parts := strings.Split(stored, "$")
	if len(parts) != hashParts || parts[0] != "" || parts[1] != hashAlgorithm || parts[2] != versionEncoded {
		return nil, nil, false
	}
	params := strings.Split(parts[3], ",")
	if len(params) != hashParamCount {
		return nil, nil, false
	}
	for i, want := range []string{
		"m=" + strconv.Itoa(hashMemoryKiB),
		"t=" + strconv.Itoa(hashTime),
		"p=" + strconv.Itoa(hashThreads),
	} {
		if params[i] != want {
			return nil, nil, false
		}
	}
	salt, err := base64.RawStdEncoding.Strict().DecodeString(parts[4])
	if err != nil || len(salt) != hashSaltBytes {
		return nil, nil, false
	}
	key, err = base64.RawStdEncoding.Strict().DecodeString(parts[5])
	if err != nil || len(key) != hashKeyBytes {
		return nil, nil, false
	}
	return salt, key, true
}
