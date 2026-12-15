package paginate_test

import (
	"slices"
	"testing"

	"paginate"
)

func TestGraderPageEdgeCases(t *testing.T) {
	makeItems := func(n int) []int {
		out := make([]int, n)
		for i := range out {
			out[i] = i + 1
		}
		return out
	}

	cases := []struct {
		name       string
		n          int
		page       int
		pageSize   int
		wantItems  []int
		wantPage   int
		wantSize   int
		wantPages  int
		wantPrev   bool
		wantNext   bool
	}{
		{"nil_page1", 0, 1, 5, nil, 1, 5, 0, false, false},
		{"nil_page2", 0, 2, 5, nil, 2, 5, 0, false, false},
		{"single_item_size1", 1, 1, 1, []int{1}, 1, 1, 1, false, false},
		{"single_item_size5", 1, 1, 5, []int{1}, 1, 5, 1, false, false},
		{"exact_mult_first", 10, 1, 5, []int{1, 2, 3, 4, 5}, 1, 5, 2, false, true},
		{"exact_mult_last", 10, 2, 5, []int{6, 7, 8, 9, 10}, 2, 5, 2, true, false},
		{"exact_mult_past", 10, 3, 5, nil, 3, 5, 2, true, false},
		{"exact_mult_size1", 3, 3, 1, []int{3}, 3, 1, 3, true, false},
		{"non_mult_middle", 11, 2, 5, []int{6, 7, 8, 9, 10}, 2, 5, 3, true, true},
		{"non_mult_last", 11, 3, 5, []int{11}, 3, 5, 3, true, false},
		{"default_page_size", 40, 2, 0, makeItems(40)[20:40], 2, paginate.DefaultPageSize, 2, true, false},
		{"negative_page_clamps", 5, -3, 5, []int{1, 2, 3, 4, 5}, 1, 5, 1, false, false},
		{"negative_size_defaults", 20, 1, -5, makeItems(20), 1, paginate.DefaultPageSize, 1, false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var items []int
			if tc.n > 0 {
				items = makeItems(tc.n)
			}
			got := paginate.Page(items, tc.page, tc.pageSize)
			if !slices.Equal(got.Items, tc.wantItems) {
				t.Errorf("Items = %v, want %v", got.Items, tc.wantItems)
			}
			if got.Page != tc.wantPage || got.PageSize != tc.wantSize || got.TotalItems != tc.n || got.TotalPages != tc.wantPages {
				t.Errorf("meta = (page=%d size=%d total=%d pages=%d), want (%d %d %d %d)",
					got.Page, got.PageSize, got.TotalItems, got.TotalPages,
					tc.wantPage, tc.wantSize, tc.n, tc.wantPages)
			}
			if got.HasPrev != tc.wantPrev || got.HasNext != tc.wantNext {
				t.Errorf("flags = (prev=%v next=%v), want (%v %v)", got.HasPrev, got.HasNext, tc.wantPrev, tc.wantNext)
			}
		})
	}
}

func TestGraderUnrelatedHelpersIntact(t *testing.T) {
	if got := paginate.Offset(0, 0); got != 0 {
		t.Fatalf("Offset(0, 0) = %d, want 0", got)
	}
	if got := paginate.Offset(4, 15); got != 45 {
		t.Fatalf("Offset(4, 15) = %d, want 45", got)
	}
	if got := paginate.ClampPage(0, 5); got != 1 {
		t.Fatalf("ClampPage(0, 5) = %d, want 1", got)
	}
	if got := paginate.ClampPage(3, 0); got != 1 {
		t.Fatalf("ClampPage(3, 0) = %d, want 1", got)
	}
	if got := paginate.ClampPage(7, 4); got != 4 {
		t.Fatalf("ClampPage(7, 4) = %d, want 4", got)
	}
}
