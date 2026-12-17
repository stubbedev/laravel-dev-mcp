package resp

import "testing"

func TestSlotMatchesRedis(t *testing.T) {
	t.Parallel()

	cases := map[string]int{
		"123456789":              12739,
		"hello":                  866,
		"bar":                    5061,
		"{user1000}.following":   Slot("user1000"),
		"{user1000}.followers":   Slot("user1000"),
		"foo{}{bar}":             Slot("foo{}{bar}"),
		"foo{{bar}}zap":          Slot("{bar"),
		"foo{bar}{zap}":          Slot("bar"),
		"queues:{default}":       Slot("default"),
		"queues:{default}:delay": Slot("default"),
		"":                       0,
	}

	for key, want := range cases {
		if got := Slot(key); got != want {
			t.Errorf("Slot(%q) = %d, want %d", key, got, want)
		}
	}

	if got := crc16("123456789"); got != 0x31C3 {
		t.Errorf("crc16(123456789) = %#x, want 0x31c3 (CRC16/XMODEM)", got)
	}
}

func TestHashTagIsTheFirstNonEmptyBraces(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"plain":          "plain",
		"a{b}c":          "b",
		"{}{b}":          "{}{b}",
		"a{b":            "a{b",
		"a}b{c}":         "c",
		"{{b}}":          "{b",
		"prefix:{q}:{r}": "q",
	}

	for key, want := range cases {
		if got := hashTag(key); got != want {
			t.Errorf("hashTag(%q) = %q, want %q", key, got, want)
		}
	}
}

func TestParseRedirect(t *testing.T) {
	t.Parallel()

	cases := []struct {
		message string
		want    redirect
		ok      bool
	}{
		{message: "MOVED 3999 127.0.0.1:6381", want: redirect{kind: RedirectMoved, addr: "127.0.0.1:6381"}, ok: true},
		{message: "ASK 3999 10.0.0.2:7000", want: redirect{kind: RedirectAsk, addr: "10.0.0.2:7000"}, ok: true},
		{message: "MOVED 3999 :6381", want: redirect{kind: RedirectMoved, addr: "192.168.1.9:6381"}, ok: true},
		{message: "CLUSTERDOWN The cluster is down", want: redirect{kind: "", addr: ""}, ok: false},
		{message: "ERR unknown command", want: redirect{kind: "", addr: ""}, ok: false},
	}

	for _, test := range cases {
		got, ok := parseRedirect(&ReplyError{Message: test.message}, "192.168.1.9:7000")
		if ok != test.ok || got != test.want {
			t.Errorf("parseRedirect(%q) = %+v, %t; want %+v, %t", test.message, got, ok, test.want, test.ok)
		}
	}
}

func TestParseSlotsTakesAnEmptyHostAsTheRepliersAndOrdersBySlot(t *testing.T) {
	t.Parallel()

	reply := []any{
		[]any{int64(8192), int64(16383), []any{"", int64(7001), "b"}},
		[]any{int64(0), int64(8191), []any{"10.0.0.1", int64(7000), "a"}, []any{"10.0.0.3", int64(7002), "r"}},
	}

	ranges, err := parseSlots(reply, "10.0.0.2")
	if err != nil {
		t.Fatal(err)
	}

	want := []slotRange{
		{first: 0, last: 8191, primary: "10.0.0.1:7000"},
		{first: 8192, last: 16383, primary: "10.0.0.2:7001"},
	}
	if len(ranges) != len(want) || ranges[0] != want[0] || ranges[1] != want[1] {
		t.Errorf("parseSlots = %+v, want %+v", ranges, want)
	}

	_, err = parseSlots([]any{[]any{int64(0), int64(1), []any{unknownEndpoint, int64(7000)}}}, "10.0.0.2")
	if err == nil {
		t.Error("parseSlots of a primary at an unknown endpoint succeeded, want an error")
	}
}
