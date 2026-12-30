package main

import (
	"bufio"
	"fmt"
	"strings"
	"testing"
)

func TestStdinLineBoundary(t *testing.T) {
	for _, ending := range []string{"\n", "\r\n"} {
		for _, size := range []int{bufio.MaxScanTokenSize - 1, bufio.MaxScanTokenSize, bufio.MaxScanTokenSize + 1} {
			t.Run(fmt.Sprintf("delimiter%d/beforeLF%d", len(ending), size), func(t *testing.T) {
				line := strings.Repeat("x", size+1-len(ending))
				var items []input
				for item := range scanInput(t.Context(), strings.NewReader("before\n"+line+ending+"after\n")) {
					item.acknowledge(t.Context())
					item.ack = nil
					items = append(items, item)
				}
				if len(items) < 2 || items[0] != (input{line: "before"}) {
					t.Fatal("missing first sentinel")
				}
				if size >= bufio.MaxScanTokenSize {
					if len(items) != 2 || items[1].err == nil {
						t.Fatal("expected terminal scanner error")
					}
				} else if len(items) != 3 || items[1] != (input{line: line}) || items[2] != (input{line: "after"}) {
					t.Fatal("expected full line and both sentinels")
				}
			})
		}
	}
}
