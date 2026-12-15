package paginate

import (
	"slices"
	"testing"
)

func TestPageBasic(t *testing.T) {
	items := []int{1, 2, 3, 4, 5, 6, 7}

	p1 := Page(items, 1, 3)
	if !slices.Equal(p1.Items, []int{1, 2, 3}) || p1.TotalPages != 3 || p1.HasPrev || !p1.HasNext {
		t.Fatalf("page 1 = %+v", p1)
	}

	p3 := Page(items, 3, 3)
	if !slices.Equal(p3.Items, []int{7}) || p3.TotalPages != 3 || !p3.HasPrev || p3.HasNext {
		t.Fatalf("page 3 = %+v", p3)
	}
}

func TestPageExactMultiple(t *testing.T) {
	items := []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	p2 := Page(items, 2, 5)
	if !slices.Equal(p2.Items, []int{6, 7, 8, 9, 10}) {
		t.Fatalf("Items = %v, want [6 7 8 9 10]", p2.Items)
	}
	if p2.TotalPages != 2 {
		t.Fatalf("TotalPages = %d, want 2", p2.TotalPages)
	}
	if p2.HasNext {
		t.Fatalf("HasNext = true on last page, want false")
	}
}

func TestPageEmpty(t *testing.T) {
	got := Page([]int{}, 1, 5)
	if got.TotalPages != 0 || got.HasPrev || got.HasNext || len(got.Items) != 0 {
		t.Fatalf("empty page = %+v, want TotalPages=0 HasPrev=false HasNext=false Items=[]", got)
	}
}

func TestOffsetAndClamp(t *testing.T) {
	if got := Offset(3, 10); got != 20 {
		t.Fatalf("Offset(3, 10) = %d, want 20", got)
	}
	if got := ClampPage(5, 3); got != 3 {
		t.Fatalf("ClampPage(5, 3) = %d, want 3", got)
	}
}
