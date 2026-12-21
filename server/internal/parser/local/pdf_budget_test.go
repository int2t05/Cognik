package local

import (
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"strings"
	"testing"
)

func TestPDFImageBudget(t *testing.T) {
	var entries []imageEntry
	remaining := int64(5)
	first := model.Image{}
	first.Reader = strings.NewReader("abc")
	if err := appendPDFImage(&entries, &remaining, first); err != nil {
		t.Fatal(err)
	}
	second := strings.NewReader("123456")
	img := model.Image{}
	img.Reader = second
	if err := appendPDFImage(&entries, &remaining, img); err == nil || second.Len() != 3 || len(entries) != 1 || string(entries[0].data) != "abc" {
		t.Fatalf("unexpected image budget: err=%v unread=%d entries=%d", err, second.Len(), len(entries))
	}
}
