package paginate

// DefaultPageSize is used when a caller passes a pageSize less than 1.
const DefaultPageSize = 20

// Result holds one slice page along with its pagination metadata.
type Result[T any] struct {
	Items      []T
	Page       int
	PageSize   int
	TotalItems int
	TotalPages int
	HasPrev    bool
	HasNext    bool
}

// Page slices items into a 1-indexed page of size pageSize.
// Values of page < 1 default to 1; values of pageSize < 1 default to DefaultPageSize.
func Page[T any](items []T, page, pageSize int) Result[T] {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = DefaultPageSize
	}

	total := len(items)
	totalPages := 0
	if total > 0 {
		totalPages = (total + pageSize - 1) / pageSize
	}

	start := (page - 1) * pageSize
	if start >= total {
		return Result[T]{
			Page:       page,
			PageSize:   pageSize,
			TotalItems: total,
			TotalPages: totalPages,
			HasPrev:    page > 1 && totalPages > 0,
			HasNext:    false,
		}
	}

	end := start + pageSize
	if end > total {
		end = total
	}
	return Result[T]{
		Items:      items[start:end],
		Page:       page,
		PageSize:   pageSize,
		TotalItems: total,
		TotalPages: totalPages,
		HasPrev:    page > 1,
		HasNext:    page < totalPages,
	}
}

// Offset returns the 0-based starting index for a 1-indexed page and pageSize.
func Offset(page, pageSize int) int {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = DefaultPageSize
	}
	return (page - 1) * pageSize
}

// ClampPage clamps page into [1, totalPages], or returns 1 if totalPages < 1.
func ClampPage(page, totalPages int) int {
	if totalPages < 1 || page < 1 {
		return 1
	}
	if page > totalPages {
		return totalPages
	}
	return page
}
