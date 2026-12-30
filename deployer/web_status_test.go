package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStatusReportsStoredWebhookRegistration(t *testing.T) {
	for _, tc := range []struct {
		name         string
		personal     bool
		organization bool
		result       *WebhookRegistrationResult
		want         string
		unwanted     string
	}{
		{name: "restart with personal hook", personal: true, want: "用户级 Webhook 已注册", unwanted: "正在注册"},
		{name: "restart with organization hook", personal: true, organization: true, want: "1 个组织", unwanted: "正在注册"},
		{name: "no registration offers authorization", want: `href="/oauth/start"`, unwanted: "正在注册"},
		{name: "registration running", personal: true, result: &WebhookRegistrationResult{InProgress: true}, want: "正在注册", unwanted: "已注册"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store := newTestTokenStoreAt(t, dir)
			if err := store.Set("Alice", &UserToken{AccessToken: "token"}); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if tc.personal {
				if err := store.PutHook(ctx, HookCredential{Key: "user", Secret: []byte("s"), PrincipalUsername: "Alice", ScopeType: ScopeUser, ScopeName: "Alice", GiteaHookID: 1}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.organization {
				if err := store.PutHook(ctx, HookCredential{Key: "org", Secret: []byte("s"), PrincipalUsername: "Alice", ScopeType: ScopeOrganization, ScopeName: "team", GiteaHookID: 2}); err != nil {
					t.Fatal(err)
				}
				if err := store.PutOrganizationHookAuthorizer(ctx, "team", "Alice", "org"); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			store = newTestTokenStoreAt(t, dir)
			defer store.Close()
			if tc.result != nil {
				store.SetRegistrationResult("Alice", tc.result)
			}
			w := httptest.NewRecorder()
			NewWebHandler(nil, store, "pages.test", "secret").HandleStatus(w, httptest.NewRequest(http.MethodGet, "/status", nil))
			if body := w.Body.String(); !strings.Contains(body, tc.want) || strings.Contains(body, tc.unwanted) {
				t.Fatalf("want %q without %q in: %s", tc.want, tc.unwanted, body)
			}
		})
	}
}
