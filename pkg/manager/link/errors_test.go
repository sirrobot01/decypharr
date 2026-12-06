package link

import "testing"

func TestErrorCodeToLinkErrorRefetchesExpiredLinks(t *testing.T) {
	for _, code := range []string{"400", "403", "410", "link_expired"} {
		if err := ErrorCodeToLinkError(code); !err.ShouldRefetch() {
			t.Errorf("code %s: category = %v, want refetchable", code, err.Category)
		}
	}
	if err := ErrorCodeToLinkError("link_not_found"); !err.IsPermanent() {
		t.Errorf("link_not_found: category = %v, want permanent", err.Category)
	}
}

func TestErrorCodeToLinkErrorRetriesServerErrors(t *testing.T) {
	for _, code := range []string{"500", "502", "503", "504", "520", "522", "525"} {
		if err := ErrorCodeToLinkError(code); !err.ShouldRetry() {
			t.Errorf("code %s: category = %v, want retryable", code, err.Category)
		}
	}
}

func TestErrorCodeToLinkErrorUnknownCodeIsNotPermanent(t *testing.T) {
	for _, code := range []string{"418", "some_new_provider_code"} {
		if err := ErrorCodeToLinkError(code); err.IsPermanent() {
			t.Errorf("code %s: category = %v, want non-permanent", code, err.Category)
		}
	}
	for _, code := range []string{"401", "404", "link_not_found", "file_not_available"} {
		if err := ErrorCodeToLinkError(code); !err.IsPermanent() {
			t.Errorf("code %s: category = %v, want permanent", code, err.Category)
		}
	}
}
