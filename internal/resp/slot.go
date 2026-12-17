package resp

import "strings"

// Slots is how many hash slots a Redis Cluster splits its keys into.
const Slots = 16384

const (
	crc16Poly = 0x1021
	crc16Bits = 8
	crc16High = 0x8000
)

// Slot is the hash slot of key in a Redis Cluster: the CRC16 of its hash
// tag, the text between the first { and the next } when that is not empty,
// else of the whole key, modulo Slots.
func Slot(key string) int {
	return int(crc16(hashTag(key)) % Slots)
}

func hashTag(key string) string {
	_, tagged, found := strings.Cut(key, "{")
	if !found {
		return key
	}

	tag, _, closed := strings.Cut(tagged, "}")
	if !closed || tag == "" {
		return key
	}

	return tag
}

func crc16(data string) uint16 {
	var sum uint16

	for i := range len(data) {
		sum ^= uint16(data[i]) << crc16Bits

		for range crc16Bits {
			if sum&crc16High != 0 {
				sum = sum<<1 ^ crc16Poly
			} else {
				sum <<= 1
			}
		}
	}

	return sum
}
