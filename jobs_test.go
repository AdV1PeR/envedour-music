package main

import (
	"context"
	"testing"

	"gopkg.in/telebot.v3"
)

func resetJobs() {
	jobsMu.Lock()
	jobsByID = make(map[int64]*activeJob)
	jobsNextID = 0
	jobsMu.Unlock()
}

func addTestJob(chatID, userID int64, status telebot.Editable) (*activeJob, context.Context) {
	ctx, cancel := context.WithCancel(context.Background())
	j := &activeJob{
		id:     jobsNextID + 1,
		chatID: chatID,
		userID: userID,
		status: status,
		ctx:    ctx,
		cancel: cancel,
	}
	jobsMu.Lock()
	jobsNextID++
	jobsByID[j.id] = j
	jobsMu.Unlock()
	return j, ctx
}

func TestStopJobsOnlyStopsOwnInChat(t *testing.T) {
	resetJobs()
	defer resetJobs()

	mine, mineCtx := addTestJob(10, 1, telebot.StoredMessage{MessageID: "1", ChatID: 10})
	other, otherCtx := addTestJob(10, 2, telebot.StoredMessage{MessageID: "2", ChatID: 10})
	otherChat, otherChatCtx := addTestJob(20, 1, telebot.StoredMessage{MessageID: "3", ChatID: 20})
	_ = mine
	_ = other
	_ = otherChat

	stopped := stopJobs(10, 1)
	if len(stopped) != 1 {
		t.Fatalf("stopped %d jobs, want 1", len(stopped))
	}
	if mineCtx.Err() == nil {
		t.Fatal("caller's own job was not cancelled")
	}
	if otherCtx.Err() != nil {
		t.Fatal("another user's job in the same chat was cancelled")
	}
	if otherChatCtx.Err() != nil {
		t.Fatal("caller's job in another chat was cancelled")
	}
}

func TestStopAllJobsStopsEverything(t *testing.T) {
	resetJobs()
	defer resetJobs()

	j1, c1 := addTestJob(10, 1, telebot.StoredMessage{MessageID: "1", ChatID: 10})
	j2, c2 := addTestJob(20, 2, telebot.StoredMessage{MessageID: "2", ChatID: 20})
	_ = j1
	_ = j2

	stopped := stopAllJobs()
	if len(stopped) != 2 {
		t.Fatalf("stop_all stopped %d jobs, want 2", len(stopped))
	}
	if c1.Err() == nil || c2.Err() == nil {
		t.Fatal("stop_all did not cancel every job")
	}
}

func TestStopJobsNeverStopsOtherUsersEvenForAdmin(t *testing.T) {
	resetJobs()
	defer resetJobs()

	mine, mineCtx := addTestJob(10, 999, nil)
	other, otherCtx := addTestJob(10, 2, nil)
	_ = mine
	_ = other

	stopped := stopJobs(10, 999)
	if len(stopped) != 0 {
		t.Fatalf("stopJobs stopped %d jobs, want 0 (status nil)", len(stopped))
	}
	if mineCtx.Err() == nil {
		t.Fatal("admin's own /stop job was not cancelled")
	}
	if otherCtx.Err() != nil {
		t.Fatal("/stop cancelled another user's job")
	}
}

func TestFinishRemovesJobFromRegistry(t *testing.T) {
	resetJobs()
	defer resetJobs()

	j, ctx := addTestJob(10, 1, nil)
	j.finish()

	if ctx.Err() == nil {
		t.Fatal("finish did not cancel the job context")
	}
	jobsMu.Lock()
	_, present := jobsByID[j.id]
	jobsMu.Unlock()
	if present {
		t.Fatal("finished job is still registered")
	}
}
