package ipc

import (
	"context"
	"errors"
	"time"
)

const (
	Command_update_status   = "update_status"
	Command_check_update    = "check_update"
	Command_apply_update    = "apply_update"
	Command_set_auto_update = "set_auto_update"
)

const (
	Error_update_disabled = "update_disabled"
	Error_no_update       = "no_update"
)

var (
	Err_update_disabled = errors.New("ipc: updates are disabled in this build")
	Err_no_update       = errors.New("ipc: no update is staged to apply")
)

var (
	Remote_update_disabled = &Remote_error{Code: Error_update_disabled}
	Remote_no_update       = &Remote_error{Code: Error_no_update}
)

// Update_status mirrors internal/update.Snapshot over the pipe without
// importing internal/update into internal/ipc.
type Update_status struct {
	Enabled          bool       `json:"enabled"`
	Auto_update      bool       `json:"auto_update"`
	Phase            string     `json:"phase"`
	Current_version  string     `json:"current_version,omitempty"`
	Latest_version   string     `json:"latest_version,omitempty"`
	Staged_version   string     `json:"staged_version,omitempty"`
	Staged_urgent    bool       `json:"staged_urgent,omitempty"`
	Staged_released  *time.Time `json:"staged_released_at,omitempty"`
	Staged_size      int64      `json:"staged_size,omitempty"`
	Downloaded_bytes int64      `json:"downloaded_bytes,omitempty"`
	Total_bytes      int64      `json:"total_bytes,omitempty"`
	Last_checked_at  *time.Time `json:"last_checked_at,omitempty"`
	Last_error_code  string     `json:"last_error_code,omitempty"`
	Last_error       string     `json:"last_error,omitempty"`
	Failed_version   string     `json:"failed_version,omitempty"`
	Failed_at        *time.Time `json:"failed_at,omitempty"`
}

type Set_auto_update_params struct {
	Enabled bool `json:"enabled"`
}

// Update_service is optional so older services and test doubles stay usable.
type Update_service interface {
	Update_status(ctx context.Context) (Update_status, error)
	Check_update(ctx context.Context) (Update_status, error)
	Apply_update(ctx context.Context) (Update_status, error)
	Set_auto_update(ctx context.Context, params Set_auto_update_params) (Update_status, error)
}

func (c *Client) Update_status(ctx context.Context) (Update_status, error) {
	var result Update_status
	resp, err := c.call(ctx, Command_update_status, nil)
	if err != nil {
		return result, err
	}
	return result, decode_result(resp, &result)
}

func (c *Client) Check_update(ctx context.Context) (Update_status, error) {
	var result Update_status
	resp, err := c.call(ctx, Command_check_update, nil)
	if err != nil {
		return result, err
	}
	return result, decode_result(resp, &result)
}

func (c *Client) Apply_update(ctx context.Context) (Update_status, error) {
	var result Update_status
	resp, err := c.call(ctx, Command_apply_update, nil)
	if err != nil {
		return result, err
	}
	return result, decode_result(resp, &result)
}

func (c *Client) Set_auto_update(ctx context.Context, params Set_auto_update_params) (Update_status, error) {
	var result Update_status
	resp, err := c.call(ctx, Command_set_auto_update, params)
	if err != nil {
		return result, err
	}
	return result, decode_result(resp, &result)
}

func (h *conn_handler) update_service(id string) (Update_service, bool) {
	service, ok := h.service.(Update_service)
	if !ok {
		h.write_response(Response{Type: Type_response, Id: id, Ok: false,
			Error: &Error_body{Code: Error_unknown_command, Message: "update commands unavailable"}})
		return nil, false
	}
	return service, true
}
