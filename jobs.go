package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/telebot.v3"
)

// queueMaxWait / downloadJobTimeout are read from the environment on every
// call so the operator can tune them without a rebuild.
func queueMaxWait() time.Duration {
	return envDuration("QUEUE_MAX_WAIT", 15*time.Minute)
}

func downloadJobTimeout() time.Duration {
	return envDuration("DOWNLOAD_JOB_TIMEOUT", 10*time.Minute)
}

// envDuration parses a Go duration string ("15m", "90s"). Invalid or empty
// values fall back to the default.
func envDuration(name string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	return fallback
}

// ---- Access lists ----

// allowedUserIDs gates the handlers when ALLOWED_USER_IDS is set. Filled after
// godotenv.Load() in main, so values from .env are honoured outside systemd.
var allowedUserIDs = map[int64]bool{}

// ownerUserIDs is the set allowed to run /stop_all. It is ADMIN_USER_IDS,
// falling back to ALLOWED_USER_IDS when no dedicated admin list is set.
var ownerUserIDs = map[int64]bool{}

func parseIDSet(raw string) map[int64]bool {
	ids := make(map[int64]bool)
	for _, field := range strings.Split(raw, ",") {
		if id, err := strconv.ParseInt(strings.TrimSpace(field), 10, 64); err == nil && id != 0 {
			ids[id] = true
		}
	}
	return ids
}

func initAccessLists() {
	allowedUserIDs = parseIDSet(os.Getenv("ALLOWED_USER_IDS"))
	ownerUserIDs = parseIDSet(os.Getenv("ADMIN_USER_IDS"))
	if len(ownerUserIDs) == 0 {
		ownerUserIDs = parseIDSet(os.Getenv("ALLOWED_USER_IDS"))
	}
}

// ---- Active job registry (powers /stop) ----

type activeJob struct {
	id      int64
	chatID  int64
	userID  int64
	label   string
	started time.Time
	status  telebot.Editable
	ctx     context.Context
	cancel  context.CancelFunc
}

var (
	jobsMu     sync.Mutex
	jobsByID   = make(map[int64]*activeJob)
	jobsNextID int64
)

// startJob registers a cancellable job. The returned ctx must be threaded into
// the download pipeline; finish() must be deferred by the caller.
func startJob(c telebot.Context, label string, status telebot.Editable) *activeJob {
	var chatID, userID int64
	if chat := c.Chat(); chat != nil {
		chatID = chat.ID
	}
	if sender := c.Sender(); sender != nil {
		userID = sender.ID
	}

	ctx, cancel := context.WithCancel(context.Background())
	j := &activeJob{
		chatID:  chatID,
		userID:  userID,
		label:   label,
		started: time.Now(),
		status:  status,
		ctx:     ctx,
		cancel:  cancel,
	}

	jobsMu.Lock()
	jobsNextID++
	j.id = jobsNextID
	jobsByID[j.id] = j
	jobsMu.Unlock()
	return j
}

// finish cancels the job context and removes the job from the registry.
func (j *activeJob) finish() {
	j.cancel()
	jobsMu.Lock()
	delete(jobsByID, j.id)
	jobsMu.Unlock()
}

// stopJobs cancels only the caller's own jobs in the current chat, even when
// the caller is an admin. Use stopAllJobs for the privileged /stop_all.
func stopJobs(chatID, userID int64) []telebot.Editable {
	var stopped []telebot.Editable
	jobsMu.Lock()
	for _, j := range jobsByID {
		if j.userID != userID || j.chatID != chatID {
			continue
		}
		j.cancel()
		if j.status != nil {
			stopped = append(stopped, j.status)
		}
	}
	jobsMu.Unlock()
	return stopped
}

// stopAllJobs cancels every active job across all users and chats.
func stopAllJobs() []telebot.Editable {
	var stopped []telebot.Editable
	jobsMu.Lock()
	for _, j := range jobsByID {
		j.cancel()
		if j.status != nil {
			stopped = append(stopped, j.status)
		}
	}
	jobsMu.Unlock()
	return stopped
}

func handleStop(c telebot.Context, b *telebot.Bot) error {
	sender := c.Sender()
	var userID, chatID int64
	if sender != nil {
		userID = sender.ID
	}
	if chat := c.Chat(); chat != nil {
		chatID = chat.ID
	}

	stopped := stopJobs(chatID, userID)
	for _, status := range stopped {
		_, _ = b.Edit(status, "⏹ Остановлено.")
	}
	if len(stopped) == 0 {
		return c.Send("Активных загрузок нет.")
	}
	return c.Send(fmt.Sprintf("⏹ Останавливаю загрузок: %d.", len(stopped)))
}

func handleStopAll(c telebot.Context, b *telebot.Bot) error {
	sender := c.Sender()
	if sender == nil || !ownerUserIDs[sender.ID] {
		return c.Send("⛔️ Команда только для администратора.")
	}

	stopped := stopAllJobs()
	for _, status := range stopped {
		_, _ = b.Edit(status, "⏹ Остановлено администратором.")
	}
	if len(stopped) == 0 {
		return c.Send("Активных загрузок нет.")
	}
	return c.Send(fmt.Sprintf("⏹ Останавливаю все загрузки: %d.", len(stopped)))
}

// downloadErrorText turns pipeline errors into short user-facing messages.
func downloadErrorText(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "⏹ Остановлено."
	case errors.Is(err, errQueueTimeout), errors.Is(err, context.DeadlineExceeded):
		return "⌛ Превышено время загрузки — попробуй позже."
	default:
		return "❌ Download failed: " + err.Error()
	}
}

// isAbortError reports whether err means the job was stopped or timed out and
// therefore should not fall through to the "try another source" UI.
func isAbortError(err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, errQueueTimeout)
}
