package agentapi

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"
)

func (f *fakeBackend) SetRole(_ context.Context, c Caller, name string, r SetRoleRequest) (RevokeSessionsResponse, error) {
	return RevokeSessionsResponse{SessionsRevoked: 2}, f.rec("SetRole", c, name, r)
}
func (f *fakeBackend) RevokeSessions(_ context.Context, c Caller, name string) (RevokeSessionsResponse, error) {
	return RevokeSessionsResponse{SessionsRevoked: 3}, f.rec("RevokeSessions", c, name)
}
func (f *fakeBackend) EnrollTOTP(_ context.Context, c Caller, name string, r EnrollTOTPRequest) error {
	return f.rec("EnrollTOTP", c, name, r)
}
func (f *fakeBackend) ResetTOTP(_ context.Context, c Caller, name string) error {
	return f.rec("ResetTOTP", c, name)
}
func (f *fakeBackend) MarkNotificationsRead(_ context.Context, c Caller, r MarkReadRequest) (MarkReadResponse, error) {
	return MarkReadResponse{Marked: int64(len(r.IDs))}, f.rec("MarkNotificationsRead", c, r)
}

func TestPanelEndpointsRoundTrip(t *testing.T) {
	fb := &fakeBackend{}
	_, c := newTestServer(t, fb)
	ctx := context.Background()
	who := Caller{Actor: "panel:alice", IP: "203.0.113.9"}
	const secret = "JBSWY3DPEHPK3PXPJBSWY3DP"

	tests := []struct {
		name string
		call func() (any, error)
		want any
		args []any
	}{
		{"SetRole", func() (any, error) { return c.SetRole(ctx, who, "bob", SetRoleRequest{Role: "operator"}) },
			RevokeSessionsResponse{SessionsRevoked: 2}, []any{"bob", SetRoleRequest{Role: "operator"}}},
		{"RevokeSessions", func() (any, error) { return c.RevokeSessions(ctx, who, "bob") },
			RevokeSessionsResponse{SessionsRevoked: 3}, []any{"bob"}},
		{"EnrollTOTP", func() (any, error) {
			return nil, c.EnrollTOTP(ctx, who, "bob", EnrollTOTPRequest{Secret: secret, Code: "123456"})
		}, nil, []any{"bob", EnrollTOTPRequest{Secret: secret, Code: "123456"}}},
		{"ResetTOTP", func() (any, error) { return nil, c.ResetTOTP(ctx, who, "bob") }, nil, []any{"bob"}},
		{"MarkNotificationsRead", func() (any, error) {
			return c.MarkNotificationsRead(ctx, who, MarkReadRequest{IDs: []int64{4, 5}})
		}, MarkReadResponse{Marked: 2}, []any{MarkReadRequest{IDs: []int64{4, 5}}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.call()
			if err != nil {
				t.Fatal(err)
			}
			if tc.want != nil && !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
			calls, last, args := fb.snapshot()
			if calls[len(calls)-1] != tc.name || last.Actor != who.Actor || last.IP != who.IP {
				t.Errorf("backend saw %v %+v", calls, last)
			}
			if !reflect.DeepEqual(args, tc.args) {
				t.Errorf("args %#v, want %#v", args, tc.args)
			}
		})
	}
}

func TestPanelEndpointsValidation(t *testing.T) {
	fb := &fakeBackend{}
	sock, c := newTestServer(t, fb)
	ctx := context.Background()
	who := Caller{Actor: "panel:alice"}
	tests := []struct {
		name string
		call func() error
	}{
		{"bad role", func() error { _, err := c.SetRole(ctx, who, "bob", SetRoleRequest{Role: "root"}); return err }},
		{"bad user", func() error { _, err := c.RevokeSessions(ctx, who, "../x"); return err }},
		{"short secret", func() error { return c.EnrollTOTP(ctx, who, "bob", EnrollTOTPRequest{Secret: "ABC", Code: "123456"}) }},
		{"lowercase secret", func() error {
			return c.EnrollTOTP(ctx, who, "bob", EnrollTOTPRequest{Secret: "jbswy3dpehpk3pxp", Code: "123456"})
		}},
		{"bad code", func() error {
			return c.EnrollTOTP(ctx, who, "bob", EnrollTOTPRequest{Secret: "JBSWY3DPEHPK3PXP", Code: "12a456"})
		}},
		{"no ids", func() error { _, err := c.MarkNotificationsRead(ctx, who, MarkReadRequest{}); return err }},
		{"ids and all", func() error {
			_, err := c.MarkNotificationsRead(ctx, who, MarkReadRequest{IDs: []int64{1}, All: true})
			return err
		}},
		{"negative id", func() error {
			_, err := c.MarkNotificationsRead(ctx, who, MarkReadRequest{IDs: []int64{-1}})
			return err
		}},
		{"too many ids", func() error {
			_, err := c.MarkNotificationsRead(ctx, who, MarkReadRequest{IDs: make([]int64, MaxMarkReadIDs+1)})
			return err
		}},
		{"no actor", func() error { _, err := c.RevokeSessions(ctx, Caller{}, "bob"); return err }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(); !errors.Is(err, ErrBadRequest) {
				t.Errorf("err = %v, want bad_request", err)
			}
		})
	}
	if calls, _, _ := fb.snapshot(); len(calls) != 0 {
		t.Errorf("backend called: %v", calls)
	}
	if code, _ := rawRequest(t, sock, http.MethodGet, "/v1/users/bob/role", "", "", map[string]string{HeaderActor: "x"}); code != http.StatusMethodNotAllowed {
		t.Errorf("GET role: %d", code)
	}
	if code, _ := rawRequest(t, sock, http.MethodPost, "/v1/notifications/read", "application/json",
		`{"all":true,"extra":1}`, map[string]string{HeaderActor: "x"}); code != http.StatusBadRequest {
		t.Errorf("unknown field: %d", code)
	}
}
