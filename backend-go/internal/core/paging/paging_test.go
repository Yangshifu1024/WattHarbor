package paging

import "testing"

func TestReadLimitAndLikePattern(t *testing.T) {
	p, err := ReadLimit("page=2&page_size=25&keyword=a%25_!b", 20, 100)
	if err != nil {
		t.Fatalf("ReadLimit 失败: %v", err)
	}
	if p.Number != 2 || p.Size != 25 || p.Offset() != 25 {
		t.Fatalf("分页计算异常: %+v", p)
	}
	if _, err := ReadLimit("page=0", 20, 100); err == nil {
		t.Fatal("page=0 必须报错")
	}
	if _, err := ReadLimit("page_size=101", 20, 100); err == nil {
		t.Fatal("page_size=101 必须报错")
	}
	kw, ok := QueryFirst("keyword=first&keyword=second", "keyword")
	if !ok || kw != "first" {
		t.Fatalf("重复参数必须取首值: ok=%v kw=%q", ok, kw)
	}
	if got := LikePattern("100%_!a"); got != "%100!%!_!!a%" {
		t.Fatalf("LikePattern 转义异常: %q", got)
	}
}
