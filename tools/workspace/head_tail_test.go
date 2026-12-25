package workspace

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestHeadTailBuffer(t *testing.T) {
	input := strings.Repeat("aæ€😀", 40) // 1 to 4 bytes per rune, 400 bytes.
	for limit := 1; limit <= len(input)+1; limit++ {
		for _, chunk := range []int{1, 7, 64, len(input)} {
			b := &headTailBuffer{limit: limit}
			for rest := input; rest != ""; {
				n := min(chunk, len(rest))
				if w, err := b.Write([]byte(rest[:n])); w != n || err != nil {
					t.Fatalf("Write = %d, %v; want %d", w, err, n)
				}
				rest = rest[n:]
			}
			got := b.String()
			if limit >= len(input) {
				if got != input || b.truncated() || b.truncatedSize() != 0 {
					t.Fatalf("limit %d chunk %d: a complete stream must be unchanged", limit, chunk)
				}
				continue
			}
			head, tail, ok := strings.Cut(got, fmt.Sprintf("\n...[truncated: %d bytes in total]...\n", len(input)))
			if !ok || b.truncatedSize() != int64(len(input)) {
				t.Fatalf("limit %d chunk %d: no marker with the full size in %q", limit, chunk, got)
			}
			// Whole runes only: at most three bytes are lost at each cut.
			if !strings.HasPrefix(input, head) || !strings.HasSuffix(input, tail) || !utf8.ValidString(got) ||
				strings.ContainsRune(got, utf8.RuneError) || len(head) > limit/2 || len(head) < limit/2-3 ||
				len(tail) > limit-limit/2 || len(tail) < limit-limit/2-3 {
				t.Fatalf("limit %d chunk %d: head %q, tail %q", limit, chunk, head, tail)
			}
		}
	}
}
