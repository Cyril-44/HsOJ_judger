package checker

import (
	"context"
	"testing"
)

func TestTokenChecker(t *testing.T) {
	if got := (Token{}).Check(context.Background(), Request{Actual: []byte("1  2\n"), Expected: []byte("1 2")}); !got.Accepted {
		t.Fatal(got.Message)
	}
}
