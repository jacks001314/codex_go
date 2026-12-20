package utils

import (
	"math"
	"net/netip"
	"strings"
)

// Rust parity: the url crate's WHATWG host parser (url::host), which decides
// PathUri::has_unc_server (#69076). Go's net/url keeps hosts it parsed, so a
// file link must compare the UNC server against the WHATWG spelling itself.

// whatwgFileServerHost mirrors url::host::Host::parse for a file authority.
// It returns the serialized host the Rust url crate would store, or false
// when the Rust parser rejects the server text.
func whatwgFileServerHost(raw string) (string, bool) {
	if strings.HasPrefix(raw, "[") {
		if !strings.HasSuffix(raw, "]") {
			return "", false
		}
		inner := raw[1 : len(raw)-1]
		if strings.Contains(inner, "%") {
			return "", false
		}
		addr, err := netip.ParseAddr(inner)
		if err != nil || !addr.Is6() {
			return "", false
		}
		return "[" + whatwgIPv6String(addr) + "]", true
	}
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if b <= 0x20 || b == 0x7f || b >= 0x80 {
			return "", false
		}
		if strings.IndexByte("%#:<>?@[\\]^|", b) >= 0 {
			return "", false
		}
	}
	domain := strings.ToLower(raw)
	if domain == "" {
		return "", false
	}
	if endsInNumber(domain) {
		address, ok := parseIPv4Address(domain)
		if !ok {
			return "", false
		}
		return address, true
	}
	return domain, true
}

// whatwgIPv6String mirrors url::host::write_ipv6: lowercase hexadecimal
// pieces with the longest zero sequence compressed, without the IPv4-mapped
// dotted spelling netip uses.
func whatwgIPv6String(addr netip.Addr) string {
	bytes := addr.As16()
	var segments [8]uint16
	for i := 0; i < 8; i++ {
		segments[i] = uint16(bytes[2*i])<<8 | uint16(bytes[2*i+1])
	}
	compressStart, compressEnd := -1, -2
	longest, longestLength, start := -1, -1, -1
	for i := 0; i < 8; i++ {
		if segments[i] == 0 {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			if length := i - start; length > longestLength {
				longest, longestLength = start, length
			}
		}
		start = -1
	}
	if start >= 0 {
		if length := 8 - start; length > longestLength {
			longest, longestLength = start, length
		}
	}
	if longestLength >= 2 {
		compressStart, compressEnd = longest, longest+longestLength
	}
	var builder strings.Builder
	for i := 0; i < 8; {
		if i == compressStart {
			builder.WriteByte(':')
			if i == 0 {
				builder.WriteByte(':')
			}
			if compressEnd < 8 {
				i = compressEnd
			} else {
				break
			}
		}
		builder.WriteString(hexUint16(segments[i]))
		if i < 7 {
			builder.WriteByte(':')
		}
		i++
	}
	return builder.String()
}

func hexUint16(value uint16) string {
	const digits = "0123456789abcdef"
	if value == 0 {
		return "0"
	}
	var buffer [4]byte
	index := len(buffer)
	for value > 0 {
		index--
		buffer[index] = digits[value&0xf]
		value >>= 4
	}
	return string(buffer[index:])
}

// endsInNumber mirrors url::host::ends_in_a_number.
func endsInNumber(input string) bool {
	parts := strings.Split(input, ".")
	last := parts[len(parts)-1]
	if last == "" {
		if len(parts) == 1 {
			return false
		}
		last = parts[len(parts)-2]
	}
	if last != "" && allASCIIDigits(last) {
		return true
	}
	_, state := parseIPv4Number(last)
	return state != ipv4NumberInvalid
}

type ipv4NumberState int

const (
	ipv4NumberInvalid ipv4NumberState = iota
	ipv4NumberOK
	ipv4NumberOverflow
)

// parseIPv4Number mirrors url::host::parse_ipv4number. An overflow is a valid
// number that does not fit in u32.
func parseIPv4Number(input string) (uint32, ipv4NumberState) {
	if input == "" {
		return 0, ipv4NumberInvalid
	}
	radix := uint64(10)
	if strings.HasPrefix(input, "0x") || strings.HasPrefix(input, "0X") {
		input = input[2:]
		radix = 16
	} else if len(input) >= 2 && input[0] == '0' {
		input = input[1:]
		radix = 8
	}
	if input == "" {
		return 0, ipv4NumberOK
	}
	for i := 0; i < len(input); i++ {
		if ipv4DigitValue(input[i]) >= radix {
			return 0, ipv4NumberInvalid
		}
	}
	var value uint64
	for i := 0; i < len(input); i++ {
		digit := ipv4DigitValue(input[i])
		if value > (math.MaxUint32-digit)/radix {
			return 0, ipv4NumberOverflow
		}
		value = value*radix + digit
	}
	return uint32(value), ipv4NumberOK
}

func ipv4DigitValue(b byte) uint64 {
	switch {
	case b >= '0' && b <= '9':
		return uint64(b - '0')
	case b >= 'a' && b <= 'f':
		return uint64(b-'a') + 10
	case b >= 'A' && b <= 'F':
		return uint64(b-'A') + 10
	default:
		// Not a hexadecimal digit: make it exceed any radix.
		return math.MaxUint64
	}
}

// parseIPv4Address mirrors url::host::parse_ipv4addr and returns the dotted
// decimal spelling the url crate serializes.
func parseIPv4Address(input string) (string, bool) {
	parts := strings.Split(input, ".")
	if len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) == 0 || len(parts) > 4 {
		return "", false
	}
	numbers := make([]uint32, 0, len(parts))
	for _, part := range parts {
		number, state := parseIPv4Number(part)
		if state != ipv4NumberOK {
			return "", false
		}
		numbers = append(numbers, number)
	}
	last := numbers[len(numbers)-1]
	numbers = numbers[:len(numbers)-1]
	if last > math.MaxUint32>>(8*uint(len(numbers))) {
		return "", false
	}
	for _, number := range numbers {
		if number > 255 {
			return "", false
		}
	}
	value := last
	for counter, number := range numbers {
		value += number << (8 * uint(3-counter))
	}
	return netip.AddrFrom4([4]byte{
		byte(value >> 24),
		byte(value >> 16),
		byte(value >> 8),
		byte(value),
	}).String(), true
}

// fileServerMatchesURLHost mirrors Rust PathUri::has_unc_server: the WHATWG
// host the url crate parses must spell the UNC server as written.
func fileServerMatchesURLHost(server string) bool {
	host, ok := whatwgFileServerHost(server)
	return ok && strings.EqualFold(host, server)
}
