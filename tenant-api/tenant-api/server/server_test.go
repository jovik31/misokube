package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTenantEndpoint(t *testing.T) {
	const bearer = "Bearer test-value"
	router := SetupRouter("test-value")
	for _, tc := range []struct {
		name    string
		headers []string
		status  int
	}{
		{"missing", nil, http.StatusUnauthorized},
		{"wrong", []string{"Bearer test-other"}, http.StatusUnauthorized},
		{"ambiguous", []string{bearer, bearer}, http.StatusUnauthorized},
		{"platform namespace", []string{bearer}, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/tenant", strings.NewReader(`{"name":"system","zones":1}`))
			for _, value := range tc.headers {
				r.Header.Add("Authorization", value)
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			if w.Code != tc.status || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("unexpected result %d, headers %v", w.Code, w.Header())
			}
			if tc.status == http.StatusBadRequest && !strings.Contains(w.Body.String(), "reserved") {
				t.Fatalf("expected a reserved tenant error, got %s", w.Body)
			}
			if tc.status == http.StatusUnauthorized && w.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Fatal("expected Bearer challenge")
			}
		})
	}
}

func TestUnauthenticatedHealth(t *testing.T) {
	w := httptest.NewRecorder()
	SetupRouter("").ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("health probe returned %d", w.Code)
	}
}

func TestHelmNameLength(t *testing.T) {
	router := SetupRouter("test-value")
	for _, tc := range []struct {
		size, code int
		message    string
	}{
		{53, http.StatusConflict, "already being provisioned"},
		{54, http.StatusBadRequest, "at most 53 characters"},
	} {
		// Stop at the next guard so a valid name never needs a live cluster.
		name := strings.Repeat("a", tc.size)
		provisioning.Store(name, struct{}{})
		req := httptest.NewRequest(http.MethodPost, "/tenant", strings.NewReader(`{"name":"`+name+`","zones":1}`))
		req.Header.Set("Authorization", "Bearer test-value")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		provisioning.Delete(name)
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.message) {
			t.Errorf("length %d: unexpected response %d %s", tc.size, w.Code, w.Body)
		}
	}
}
