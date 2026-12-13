package urlnorm

import (
	"errors"
	"testing"
)

func TestNormalizeAndValidate(t *testing.T) {
	got, err := NormalizeAndValidate("HTTPS://Example.COM:443/blog/?utm_source=x&page=2#top")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "https://example.com/blog?page=2" {
		t.Fatalf("expected canonical URL, got %s", got)
	}

	gotNoScheme, err := NormalizeAndValidate("example.com")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gotNoScheme != "https://example.com/" {
		t.Fatalf("expected https://example.com/, got %s", gotNoScheme)
	}

	cases := []struct {
		raw     string
		wantErr error
	}{
		{"", ErrInvalidURL},
		{"ftp://example.com", ErrInvalidURL},
		{"javascript:alert(1)", ErrInvalidURL},
		{"http://localhost:3000", ErrBlockedTarget},
		{"https://db.internal", ErrBlockedTarget},
		{"http://169.254.169.254/latest", ErrBlockedTarget},
		{"http://100.64.0.1/", ErrBlockedTarget},
	}
	for _, tc := range cases {
		if _, err := NormalizeAndValidate(tc.raw); !errors.Is(err, tc.wantErr) {
			t.Errorf("for %q expected %v, got %v", tc.raw, tc.wantErr, err)
		}
	}
}

func TestCacheKeyDeterministic(t *testing.T) {
	k1 := CacheKey("https://example.com/", 10)
	k2 := CacheKey("https://example.com/", 10)
	k3 := CacheKey("https://example.com/", 5)
	if k1 != k2 {
		t.Fatalf("expected identical keys, got %s vs %s", k1, k2)
	}
	if k1 == k3 {
		t.Fatal("expected different max_pages to produce distinct keys")
	}
}
