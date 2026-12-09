package httpx

import "go.laravel.com/pagination"

// PageReply 将 go.laravel.com/pagination.Paginator 映射为 WattHarbor 既有的分页 JSON 结构：
// {"items": [...], "total": N, "page": P, "page_size": S}。
func PageReply[T any](p *pagination.Paginator[T], extra ...map[string]any) map[string]any {
	items := p.Items()
	if items == nil {
		items = make([]T, 0)
	}
	out := map[string]any{
		"items":     items,
		"total":     p.Total(),
		"page":      p.CurrentPage(),
		"page_size": p.PerPage(),
	}
	for _, m := range extra {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}
