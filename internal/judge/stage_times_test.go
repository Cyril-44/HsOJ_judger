package judge

import "testing"

func TestCommunicationParticipantTimes(t *testing.T) {
	number := func(value int64) *int64 { return &value }
	for _, c := range []struct {
		name  string
		total int64
		a, b  *int64
		valid bool
	}{
		{"ordinary/history", 30, nil, nil, true}, {"sum", 30, number(10), number(20), true},
		{"zero", 0, number(0), number(0), true}, {"A only", 10, number(10), nil, true},
		{"negative A", 20, number(-1), number(21), false}, {"negative B", 9, number(10), number(-1), false},
		{"wrong sum", 30, number(10), number(21), false}, {"B without A", 20, nil, number(20), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := validStageTimes(c.total, c.a, c.b); got != c.valid {
				t.Fatalf("valid=%v want %v", got, c.valid)
			}
		})
	}
}
