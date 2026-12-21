package turbo

import (
	"testing"

	"cognik/internal/shared/model"
)

func TestSourceCheckDays(t *testing.T) {
	for _, tc := range []struct {
		title, question, state string
		urgent                 bool
		want                   int
	}{
		{"基本概念", "", "", false, 7},
		{"Latest API", "", "", false, 1},
		{"", "Mathematical definition of entropy", "unchanged", false, 30},
		{"基本原理", "现行标准", "unchanged", false, 1},
		{"基本原理", "", "changed", false, 7},
		{"基本原理", "", "unchanged", true, 1},
		{"", "overpriced", "", false, 7},
	} {
		item := model.Ticket{Title: tc.title, Description: tc.question}
		if got := sourceCheckDays(item, tc.state, tc.urgent); got != tc.want {
			t.Errorf("%+v: got %d days", tc, got)
		}
	}
}
