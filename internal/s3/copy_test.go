package s3

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"oneoss/internal/store"
)

// defaultKey 取一个不限桶的密钥，用于准备测试数据。
func defaultKey(t *testing.T, s *Server) store.APIKey {
	t.Helper()
	keys, err := s.Store.ListKeys()
	if err != nil || len(keys) == 0 {
		t.Fatalf("no keys: %v", err)
	}
	return keys[0]
}

// 限定桶的密钥不能通过 x-amz-copy-source 越权读取其他桶。
// authorize() 只检查 URL 路径里的桶，源桶藏在 header 里，必须单独校验。
func TestCopyObjectSourceBucketScope(t *testing.T) {
	s, _ := newTestServer(t)
	for _, b := range []string{"alpha", "beta"} {
		if _, err := s.Store.CreateBucket(b); err != nil {
			t.Fatalf("create bucket %s: %v", b, err)
		}
	}
	owner := defaultKey(t, s)
	if rec := doScoped(t, s, owner, http.MethodPut, "/alpha/secret.txt", "TOP-SECRET"); rec.Code != http.StatusOK {
		t.Fatalf("写入源对象失败: %d %s", rec.Code, rec.Body.String())
	}

	betaOnly, err := s.Store.CreateKeyScoped("beta-only", []string{"beta"}, false)
	if err != nil {
		t.Fatal(err)
	}

	// 1) 直接读 alpha：应拒绝（基线，确认作用域本身生效）
	if rec := doScoped(t, s, betaOnly, http.MethodGet, "/alpha/secret.txt", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("直接读 alpha 应 403，实际 %d", rec.Code)
	}

	// 2) 通过 copy 读 alpha：修复前会成功（越权），修复后必须 403
	req := scopedRequest(t, s, betaOnly, http.MethodPut, "/beta/stolen.txt", "")
	req.Header.Set("x-amz-copy-source", "/alpha/secret.txt")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("跨桶 copy 应 403，实际 %d %s", rec.Code, rec.Body.String())
	}

	// 3) 确认没有真的写出对象
	if rec := doScoped(t, s, betaOnly, http.MethodGet, "/beta/stolen.txt", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("越权副本不应存在，实际 %d", rec.Code)
	}
}

// 对象键含 + 时，copy-source 必须按 path 语义解码（+ 保持字面）。
// 上游用 QueryUnescape 会把 + 变成空格，导致 NoSuchKey。
func TestCopyObjectPlusInKey(t *testing.T) {
	s, _ := newTestServer(t)
	key := defaultKey(t, s)
	if _, err := s.Store.CreateBucket("plus-bucket"); err != nil {
		t.Fatal(err)
	}
	if rec := doScoped(t, s, key, http.MethodPut, "/plus-bucket/IMG+001.jpg", "data"); rec.Code != http.StatusOK {
		t.Fatalf("写入失败: %d %s", rec.Code, rec.Body.String())
	}

	req := scopedRequest(t, s, key, http.MethodPut, "/plus-bucket/copy.jpg", "")
	req.Header.Set("x-amz-copy-source", "/plus-bucket/IMG+001.jpg")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("含 + 的键 copy 应成功，实际 %d %s", rec.Code, rec.Body.String())
	}

	if rec := doScoped(t, s, key, http.MethodGet, "/plus-bucket/copy.jpg", ""); rec.Code != http.StatusOK {
		t.Fatalf("副本应可读，实际 %d", rec.Code)
	}
}

// 含中文、空格与 URL 编码的键也要能 copy。
func TestCopyObjectEncodedKey(t *testing.T) {
	s, _ := newTestServer(t)
	key := defaultKey(t, s)
	if _, err := s.Store.CreateBucket("enc-bucket"); err != nil {
		t.Fatal(err)
	}

	if rec := doScoped(t, s, key, http.MethodPut, "/enc-bucket/2024/中文 名字.jpg", "data"); rec.Code != http.StatusOK {
		t.Fatalf("写入失败: %d %s", rec.Code, rec.Body.String())
	}

	// S3 客户端会把路径按 RFC 3986 编码后放进 copy-source
	req := scopedRequest(t, s, key, http.MethodPut, "/enc-bucket/dst.jpg", "")
	req.Header.Set("x-amz-copy-source", "/enc-bucket/2024/%E4%B8%AD%E6%96%87%20%E5%90%8D%E5%AD%97.jpg")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("编码键 copy 应成功，实际 %d %s", rec.Code, rec.Body.String())
	}

	got := doScoped(t, s, key, http.MethodGet, "/enc-bucket/dst.jpg", "")
	if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "data") {
		t.Fatalf("副本内容异常: %d %q", got.Code, got.Body.String())
	}
}
