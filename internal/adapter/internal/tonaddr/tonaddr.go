// Package tonaddr converts TON addresses between the raw form wallets report and
// catalogue refs keep ("0:<hex>") and the user-friendly one publishers write
// ("EQ..", "UQ.."). Both name the same account.
package tonaddr

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
)

const (
	tagBounceable    = 0x11
	tagNonBounceable = 0x51
	// friendlyLen is tag, workchain, 32-byte hash and CRC16-XMODEM.
	friendlyLen = 36
)

var rawRe = regexp.MustCompile(`^(-?[0-9]{1,3}):([0-9a-fA-F]{64})$`)

// Raw returns the address as "<workchain>:<lowercase hex>", from either form.
// It is false for anything else: a wrong checksum, which is how a changed or
// lower-cased friendly address shows, and an address of the test network.
func Raw(addr string) (string, bool) {
	if workchain, hash, ok := parseRaw(addr); ok {
		return format(workchain, hash), true
	}
	// The friendly form is written in either base64 alphabet. Decoding skips line
	// breaks, so the length is checked on the text too.
	if len(addr) != base64.URLEncoding.EncodedLen(friendlyLen) {
		return "", false
	}
	b, err := base64.URLEncoding.DecodeString(strings.NewReplacer("+", "-", "/", "_").Replace(addr))
	if err != nil || len(b) != friendlyLen {
		return "", false
	}
	if b[0] != tagBounceable && b[0] != tagNonBounceable {
		return "", false
	}
	body := b[:friendlyLen-2]
	if binary.BigEndian.Uint16(b[friendlyLen-2:]) != crc16XModem(body) {
		return "", false
	}
	return format(int8(body[1]), body[2:]), true // #nosec G115 -- the byte is the workchain's two's complement
}

// Bounceable returns a raw address in the user-friendly bounceable, mainnet,
// URL-safe form, and false when addr is not a raw address.
func Bounceable(addr string) (string, bool) {
	workchain, hash, ok := parseRaw(addr)
	if !ok {
		return "", false
	}
	body := make([]byte, 0, friendlyLen)
	body = append(body, tagBounceable, byte(workchain)) // #nosec G115 -- the wire byte is the workchain's two's complement
	body = append(body, hash...)
	body = binary.BigEndian.AppendUint16(body, crc16XModem(body))
	return base64.URLEncoding.EncodeToString(body), true
}

func parseRaw(addr string) (workchain int8, hash []byte, ok bool) {
	m := rawRe.FindStringSubmatch(addr)
	if m == nil {
		return 0, nil, false
	}
	wc, err := strconv.ParseInt(m[1], 10, 8)
	if err != nil {
		return 0, nil, false
	}
	hash, err = hex.DecodeString(m[2])
	if err != nil {
		return 0, nil, false
	}
	return int8(wc), hash, true
}

func format(workchain int8, hash []byte) string {
	return strconv.Itoa(int(workchain)) + ":" + hex.EncodeToString(hash)
}

func crc16XModem(data []byte) uint16 {
	var crc uint16
	for _, b := range data {
		crc ^= uint16(b) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}
