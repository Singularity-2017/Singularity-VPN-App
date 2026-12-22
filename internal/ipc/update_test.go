package ipc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
)

type fake_update_service struct {
	*fake_service
	status  Update_status
	err     error
	checked bool
	applied bool
	set_to  *bool
}

func (f *fake_update_service) Update_status(context.Context) (Update_status, error) {
	if f.err != nil {
		return Update_status{}, f.err
	}
	return f.status, nil
}

func (f *fake_update_service) Check_update(context.Context) (Update_status, error) {
	f.checked = true
	if f.err != nil {
		return Update_status{}, f.err
	}
	return f.status, nil
}

func (f *fake_update_service) Apply_update(context.Context) (Update_status, error) {
	f.applied = true
	if f.err != nil {
		return Update_status{}, f.err
	}
	return f.status, nil
}

func (f *fake_update_service) Set_auto_update(_ context.Context, params Set_auto_update_params) (Update_status, error) {
	v := params.Enabled
	f.set_to = &v
	if f.err != nil {
		return Update_status{}, f.err
	}
	f.status.Auto_update = params.Enabled
	return f.status, nil
}

func dial_update_test(t *testing.T, svc Service) *Client {
	t.Helper()
	server_conn, client_conn := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go Serve(ctx, &single_listener{conn: server_conn}, svc)
	client := New_client(client_conn)
	t.Cleanup(func() { client.Close() })
	return client
}

type single_listener struct {
	conn net.Conn
	used bool
}

func (l *single_listener) Accept() (net.Conn, error) {
	if !l.used {
		l.used = true
		return l.conn, nil
	}
	return nil, net.ErrClosed
}

func (l *single_listener) Close() error   { return nil }
func (l *single_listener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "unix"} }

func Test_update_commands_round_trip(t *testing.T) {
	svc := &fake_update_service{
		fake_service: &fake_service{},
		status: Update_status{
			Enabled:         true,
			Auto_update:     true,
			Phase:           "ready",
			Current_version: "v0.3.2",
			Staged_version:  "v0.3.3",
			Staged_size:     12345,
		},
	}
	client := dial_update_test(t, svc)

	got, err := client.Update_status(with_timeout(t))
	if err != nil || got.Staged_version != "v0.3.3" || got.Phase != "ready" {
		t.Fatalf("Update_status = %+v, %v", got, err)
	}
	if _, err := client.Check_update(with_timeout(t)); err != nil || !svc.checked {
		t.Fatalf("Check_update = %v, checked=%v", err, svc.checked)
	}
	if _, err := client.Apply_update(with_timeout(t)); err != nil || !svc.applied {
		t.Fatalf("Apply_update = %v, applied=%v", err, svc.applied)
	}
	toggled, err := client.Set_auto_update(with_timeout(t), Set_auto_update_params{Enabled: false})
	if err != nil || svc.set_to == nil || *svc.set_to || toggled.Auto_update {
		t.Fatalf("Set_auto_update = %+v, %v, set_to=%v", toggled, err, svc.set_to)
	}
}

func Test_update_error_codes_propagate(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want *Remote_error
	}{
		{err: fmt.Errorf("wrap: %w", Err_update_disabled), want: Remote_update_disabled},
		{err: fmt.Errorf("wrap: %w", Err_no_update), want: Remote_no_update},
	} {
		svc := &fake_update_service{fake_service: &fake_service{}, err: tc.err}
		client := dial_update_test(t, svc)
		_, err := client.Apply_update(with_timeout(t))
		if !errors.Is(err, tc.want) {
			t.Fatalf("Apply_update error = %v, want %v", err, tc.want)
		}
	}
}

func Test_bare_service_returns_unknown_command_for_update(t *testing.T) {
	client := dial_update_test(t, &fake_service{})
	_, err := client.Update_status(with_timeout(t))
	var remote *Remote_error
	if !errors.As(err, &remote) || remote.Code != Error_unknown_command {
		t.Fatalf("Update_status on bare Service = %v, want unknown_command", err)
	}
}
