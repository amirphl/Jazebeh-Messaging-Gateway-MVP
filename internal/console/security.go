// Package console holds authentication primitives independent of the gateway.
package console

import (
	"crypto/hmac"
	"crypto/sha1" // RFC 6238 compatibility with authenticator apps
	"encoding/binary"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

func Password(password string, salt []byte) []byte {
	return argon2.IDKey([]byte(password), salt, 3, 64*1024, 2, 32)
}
func AcceptPassword(password, user string) bool {
	if !utf8.ValidString(password) || utf8.RuneCountInString(password) < 15 || len(password) > 512 {
		return false
	}
	p := strings.ToLower(strings.TrimSpace(password))
	distinct := map[rune]bool{}
	for _, r := range p {
		if !unicode.IsSpace(r) {
			distinct[r] = true
		}
	}
	if utf8.RuneCountInString(p) < 15 || len(distinct) < 5 {
		return false
	}
	if strings.Contains((p + p)[1:len(p)*2-1], p) {
		return false
	}
	for _, v := range []string{user, "jazebeh", "password", "qwerty", "12345678", "letmein", "iloveyou", "administrator", "correct horse battery staple"} {
		if strings.Contains(p, v) {
			return false
		}
	}
	return true
}
func Code(seed []byte, step int64) string {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(step))
	h := hmac.New(sha1.New, seed)
	h.Write(b[:])
	sum := h.Sum(nil)
	offset := sum[len(sum)-1] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[offset:])&0x7fffffff)%1000000)
}
func Verify(seed []byte, code string, now, last int64) (int64, bool) {
	for _, step := range []int64{now, now - 1, now + 1} {
		if step > last && hmac.Equal([]byte(code), []byte(Code(seed, step))) {
			return step, true
		}
	}
	return last, false
}
