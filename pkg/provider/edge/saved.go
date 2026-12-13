package edge

import (
	"context"
	"runtime/trace"
	"strconv"
)

// saved.* API — internal Slack APIs for "Save for Later" panel.
// These replaced the deprecated stars.* API (March 2023).
// Only accessible with browser session tokens (xoxc/xoxd).
//
// Known endpoints:
//   - saved.list           — list saved items (filter: saved/completed/archived)
//   - saved.add            — save an item (item_type, item_id, ts)
//   - saved.delete         — remove an item from the saved list (item_type, item_id, ts)
//   - saved.update         — mark completed / set due date (item_type, item_id, ts, mark, date_due)
//   - saved.clearCompleted — bulk-remove all completed items

type savedListForm struct {
	BaseRequest
	Limit             int    `json:"limit"`
	Filter            string `json:"filter"`
	Cursor            string `json:"cursor,omitempty"`
	IncludeTombstones bool   `json:"include_tombstones"`
	WebClientFields
}

type SavedListResponse struct {
	baseResponse
	SavedItems []SavedItem `json:"saved_items"`
	Counts     SavedCounts `json:"counts"`
}

type SavedItem struct {
	ItemID           string `json:"item_id"`
	ItemType         string `json:"item_type"`
	DateCreated      int64  `json:"date_created"`
	DateDue          int64  `json:"date_due"`
	DateCompleted    int64  `json:"date_completed"`
	DateUpdated      int64  `json:"date_updated"`
	IsArchived       bool   `json:"is_archived"`
	DateSnoozedUntil int64  `json:"date_snoozed_until"`
	Ts               string `json:"ts"`
	State            string `json:"state"`
}

type SavedCounts struct {
	UncompletedCount        int `json:"uncompleted_count"`
	UncompletedOverdueCount int `json:"uncompleted_overdue_count"`
	ArchivedCount           int `json:"archived_count"`
	CompletedCount          int `json:"completed_count"`
	TotalCount              int `json:"total_count"`
}

func (cl *Client) SavedList(ctx context.Context, filter string, limit int, cursor string) (SavedListResponse, error) {
	ctx, task := trace.NewTask(ctx, "SavedList")
	defer task.End()

	form := savedListForm{
		BaseRequest:       BaseRequest{Token: cl.token},
		Limit:             limit,
		Filter:            filter,
		Cursor:            cursor,
		IncludeTombstones: true,
		WebClientFields:   webclientReason("saved-api/savedList"),
	}

	resp, err := cl.PostForm(ctx, "saved.list", values(form, true))
	if err != nil {
		return SavedListResponse{}, err
	}
	r := SavedListResponse{}
	if err := cl.ParseResponse(&r, resp); err != nil {
		return SavedListResponse{}, err
	}
	if err := r.validate("saved.list"); err != nil {
		return SavedListResponse{}, err
	}
	return r, nil
}

type savedAddForm struct {
	BaseRequest
	ItemType  string `json:"item_type"`
	ItemID    string `json:"item_id"`
	Ts        string `json:"ts,omitempty"`
	DateDue   int64  `json:"date_due,omitempty"`
	TodoState string `json:"todo_state,omitempty"`
	WebClientFields
}

// SavedAdd adds an item to the user's "Save for Later" list (saved.add).
// For messages, itemType is "message", itemID is the channel/DM ID and ts is
// the message timestamp. Replaces the deprecated stars.add API.
//
// Like the Slack web client, dateDue (unix seconds, 0 for none) and todoState
// ("to_do" to add it as a to-do, "" for a plain saved item) are sent in the
// same call.
func (cl *Client) SavedAdd(ctx context.Context, itemType, itemID, ts string, dateDue int64, todoState string) error {
	ctx, task := trace.NewTask(ctx, "SavedAdd")
	defer task.End()

	form := savedAddForm{
		BaseRequest:     BaseRequest{Token: cl.token},
		ItemType:        itemType,
		ItemID:          itemID,
		Ts:              ts,
		DateDue:         dateDue,
		TodoState:       todoState,
		WebClientFields: webclientReason("saved-api/saveMessage"),
	}

	resp, err := cl.PostForm(ctx, "saved.add", values(form, true))
	if err != nil {
		return err
	}
	r := baseResponse{}
	if err := cl.ParseResponse(&r, resp); err != nil {
		return err
	}
	if err := r.validate("saved.add"); err != nil {
		return err
	}
	return nil
}

type savedDeleteForm struct {
	BaseRequest
	ItemType string `json:"item_type"`
	ItemID   string `json:"item_id"`
	Ts       string `json:"ts,omitempty"`
	WebClientFields
}

// SavedDelete removes an item from the user's "Save for Later" list
// (saved.delete). Replaces the deprecated stars.remove API.
func (cl *Client) SavedDelete(ctx context.Context, itemType, itemID, ts string) error {
	ctx, task := trace.NewTask(ctx, "SavedDelete")
	defer task.End()

	form := savedDeleteForm{
		BaseRequest:     BaseRequest{Token: cl.token},
		ItemType:        itemType,
		ItemID:          itemID,
		Ts:              ts,
		WebClientFields: webclientReason("saved-api/removeSavedMessage"),
	}

	resp, err := cl.PostForm(ctx, "saved.delete", values(form, true))
	if err != nil {
		return err
	}
	r := baseResponse{}
	if err := cl.ParseResponse(&r, resp); err != nil {
		return err
	}
	if err := r.validate("saved.delete"); err != nil {
		return err
	}
	return nil
}

type savedUpdateForm struct {
	BaseRequest
	ItemType  string `json:"item_type"`
	ItemID    string `json:"item_id"`
	Ts        string `json:"ts"`
	Mark      string `json:"mark,omitempty"`
	TodoState string `json:"todo_state,omitempty"`
	// DateDue is a string so that an explicit "0" (clear the due date) is sent;
	// an int64 zero would be dropped by omitempty.
	DateDue string `json:"date_due,omitempty"`
	WebClientFields
}

// SavedUpdate changes a saved item's completion mark, to-do state or due
// date, sending what the Slack web client sends for each action:
//   - mark "completed": todo_state=completed and date_due=0 (unless overridden).
//   - todoState "saved" (move a to-do back to a plain saved item): date_due=0.
//   - todoState "to_do" (move a saved item to to-do) and mark "uncompleted"
//     (reopen a completed item, which implies todo_state=to_do): the caller's
//     dateDue, if any.
//   - only dateDue: edits the due date/reminder.
func (cl *Client) SavedUpdate(ctx context.Context, itemType, itemID, ts, mark, todoState string, dateDue int64) error {
	ctx, task := trace.NewTask(ctx, "SavedUpdate")
	defer task.End()

	reason := "saved-api/updateSavedMessage"
	if mark != "" || todoState != "" {
		reason = "saved-api/updateSavedItemTodoState"
	}
	dateDueStr := ""
	if dateDue > 0 {
		dateDueStr = strconv.FormatInt(dateDue, 10)
	}
	switch {
	case mark == "completed":
		reason = "manually_mark_completed"
		if todoState == "" {
			todoState = "completed"
		}
		if dateDueStr == "" {
			dateDueStr = "0"
		}
	case mark == "uncompleted" && todoState == "":
		todoState = "to_do"
	case todoState == "saved" && dateDueStr == "":
		dateDueStr = "0"
	}

	form := savedUpdateForm{
		BaseRequest:     BaseRequest{Token: cl.token},
		ItemType:        itemType,
		ItemID:          itemID,
		Ts:              ts,
		Mark:            mark,
		TodoState:       todoState,
		DateDue:         dateDueStr,
		WebClientFields: webclientReason(reason),
	}

	resp, err := cl.PostForm(ctx, "saved.update", values(form, true))
	if err != nil {
		return err
	}
	r := baseResponse{}
	if err := cl.ParseResponse(&r, resp); err != nil {
		return err
	}
	if err := r.validate("saved.update"); err != nil {
		return err
	}
	return nil
}

type savedClearCompletedForm struct {
	BaseRequest
	WebClientFields
}

func (cl *Client) SavedClearCompleted(ctx context.Context) error {
	ctx, task := trace.NewTask(ctx, "SavedClearCompleted")
	defer task.End()

	form := savedClearCompletedForm{
		BaseRequest:     BaseRequest{Token: cl.token},
		WebClientFields: webclientReason("manually_marked_all_completed"),
	}

	resp, err := cl.PostForm(ctx, "saved.clearCompleted", values(form, true))
	if err != nil {
		return err
	}
	r := baseResponse{}
	if err := cl.ParseResponse(&r, resp); err != nil {
		return err
	}
	if err := r.validate("saved.clearCompleted"); err != nil {
		return err
	}
	return nil
}
