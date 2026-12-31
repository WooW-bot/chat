package chat

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/openimsdk/chat/pkg/common/constant"
	"github.com/openimsdk/tools/apiresp"
	"github.com/openimsdk/tools/errs"
)

type liveMeetingEvent struct {
	MeetingID        string `json:"meetingID"`
	Status           string `json:"status,omitempty"`
	ParticipantCount int    `json:"participantCount,omitempty"`
	Version          int64  `json:"version"`
	Reason           string `json:"reason"`
	Timestamp        int64  `json:"timestamp"`
	// Populated when Event == "comment"
	Event    string `json:"-"`
	UserID   string `json:"userID,omitempty"`
	Nickname string `json:"nickname,omitempty"`
	Content  string `json:"content,omitempty"`
}

type liveEventBroker struct {
	mu          sync.Mutex
	subs        map[string]map[chan liveMeetingEvent]struct{}
	activeUsers map[string]map[string]int
	lastComment map[string]time.Time
	version     atomic.Int64
}

var meetingEventBroker = &liveEventBroker{
	subs:        make(map[string]map[chan liveMeetingEvent]struct{}),
	activeUsers: make(map[string]map[string]int),
	lastComment: make(map[string]time.Time),
}

func (b *liveEventBroker) subscribe(meetingID, userID string) (chan liveMeetingEvent, func()) {
	ch := make(chan liveMeetingEvent, 8)
	b.mu.Lock()
	if b.subs[meetingID] == nil {
		b.subs[meetingID] = make(map[chan liveMeetingEvent]struct{})
	}
	b.subs[meetingID][ch] = struct{}{}
	if userID != "" {
		if b.activeUsers[meetingID] == nil {
			b.activeUsers[meetingID] = make(map[string]int)
		}
		b.activeUsers[meetingID][userID]++
	}
	b.mu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			b.mu.Lock()
			if roomSubs := b.subs[meetingID]; roomSubs != nil {
				delete(roomSubs, ch)
				if len(roomSubs) == 0 {
					delete(b.subs, meetingID)
				}
			}
			if userID != "" {
				if users := b.activeUsers[meetingID]; users != nil {
					if users[userID] <= 1 {
						delete(users, userID)
					} else {
						users[userID]--
					}
					if len(users) == 0 {
						delete(b.activeUsers, meetingID)
					}
				}
			}
			b.mu.Unlock()
			close(ch)
		})
	}
	return ch, unsubscribe
}

func (b *liveEventBroker) isUserConnected(meetingID, userID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if users := b.activeUsers[meetingID]; users != nil {
		return users[userID] > 0
	}
	return false
}

func (b *liveEventBroker) allowComment(meetingID, userID string) bool {
	key := meetingID + ":" + userID
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	if prev, ok := b.lastComment[key]; ok && now.Sub(prev) < 500*time.Millisecond {
		return false
	}
	b.lastComment[key] = now
	return true
}

func (b *liveEventBroker) publishComment(meetingID, userID, nickname, content string) {
	if meetingID == "" || content == "" {
		return
	}
	ev := liveMeetingEvent{
		Event:     "comment",
		MeetingID: meetingID,
		UserID:    userID,
		Nickname:  nickname,
		Content:   content,
		Version:   b.version.Add(1),
		Reason:    "comment",
		Timestamp: time.Now().UnixMilli(),
	}
	b.dispatch(meetingID, ev)
}

func (b *liveEventBroker) publish(pub meetingRecord, reason string) {
	if pub.MeetingID == "" {
		return
	}
	ev := liveMeetingEvent{
		Event:            "state",
		MeetingID:        pub.MeetingID,
		Status:           pub.Status,
		ParticipantCount: pub.ParticipantCount,
		Version:          b.version.Add(1),
		Reason:           reason,
		Timestamp:        time.Now().UnixMilli(),
	}
	b.dispatch(pub.MeetingID, ev)
}

func (b *liveEventBroker) dispatch(meetingID string, ev liveMeetingEvent) {
	b.mu.Lock()
	roomSubs := b.subs[meetingID]
	if len(roomSubs) == 0 {
		b.mu.Unlock()
		return
	}
	targets := make([]chan liveMeetingEvent, 0, len(roomSubs))
	for ch := range roomSubs {
		targets = append(targets, ch)
	}
	b.mu.Unlock()

	for _, ch := range targets {
		select {
		case ch <- ev:
		default:
			// Slow client; drop intermediate event rather than blocking the room.
		}
	}
}

func writeSSEEvent(w http.ResponseWriter, flusher http.Flusher, ev liveMeetingEvent) bool {
	eventName := ev.Event
	if eventName == "" {
		eventName = "state"
	}
	data, err := json.Marshal(ev)
	if err != nil {
		return false
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventName, data); err != nil {
		return false
	}
	flusher.Flush()
	return true
}

// POST /meeting/comment
// Broadcasts an ephemeral live comment / danmaku strictly to clients currently
// connected to the same room's SSE stream.
func (o *Api) SendMeetingComment(c *gin.Context) {
	var req struct {
		MeetingID string `json:"meetingID"`
		Nickname  string `json:"nickname"`
		Content   string `json:"content"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		apiresp.GinError(c, errs.ErrArgs.WrapMsg(err.Error()))
		return
	}
	meetingID := strings.ReplaceAll(strings.TrimSpace(req.MeetingID), " ", "")
	content := strings.TrimSpace(req.Content)
	opUserID := c.GetString(constant.RpcOpUserID)
	if meetingID == "" || content == "" {
		apiresp.GinError(c, errs.ErrArgs.WrapMsg("meetingID and content are required"))
		return
	}
	runes := []rune(content)
	if len(runes) > 200 {
		content = string(runes[:200])
	}
	nickname := strings.TrimSpace(req.Nickname)
	if nickname == "" {
		nickname = opUserID
	}

	meetingStoreMu.RLock()
	rec, exists := meetingStore[meetingID]
	meetingStoreMu.RUnlock()
	if !exists {
		apiresp.GinError(c, errs.ErrRecordNotFound.WrapMsg("直播不存在"))
		return
	}
	if rec.Status != "ongoing" {
		apiresp.GinError(c, errs.ErrArgs.WrapMsg("直播已结束"))
		return
	}
	if !meetingEventBroker.allowComment(meetingID, opUserID) {
		apiresp.GinError(c, errs.ErrArgs.WrapMsg("发言太快，请稍后再试"))
		return
	}

	meetingEventBroker.publishComment(meetingID, opUserID, nickname, content)
	apiresp.GinSuccess(c, gin.H{"ok": true})
}

// GET /meeting/events?meetingID=<id>
// Room-scoped Server-Sent Events stream delivering instant `ended` signals and
// real-time viewer counts only to clients currently inside that room.
// When a viewer's connection drops unexpectedly (app kill / network loss) and
// does not reconnect within 3 seconds, their participant slot is automatically
// released for `live_course` rooms.
func (o *Api) MeetingEvents(c *gin.Context) {
	meetingID := strings.ReplaceAll(strings.TrimSpace(c.Query("meetingID")), " ", "")
	opUserID := c.GetString(constant.RpcOpUserID)
	if meetingID == "" {
		apiresp.GinError(c, errs.ErrArgs.WrapMsg("meetingID is required"))
		return
	}

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		apiresp.GinError(c, errs.ErrInternalServer.WrapMsg("streaming unsupported"))
		return
	}

	// Subscribe before reading the snapshot to eliminate any race window.
	ch, unsubscribe := meetingEventBroker.subscribe(meetingID, opUserID)
	defer unsubscribe()

	meetingStoreMu.RLock()
	rec, exists := meetingStore[meetingID]
	var snap meetingRecord
	if exists {
		snap = rec.publicCopy()
	}
	meetingStoreMu.RUnlock()

	if !exists {
		apiresp.GinError(c, errs.ErrRecordNotFound.WrapMsg("会议不存在"))
		return
	}

	w := c.Writer
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	initial := liveMeetingEvent{
		MeetingID:        snap.MeetingID,
		Status:           snap.Status,
		ParticipantCount: snap.ParticipantCount,
		Version:          meetingEventBroker.version.Add(1),
		Reason:           "snapshot",
		Timestamp:        time.Now().UnixMilli(),
	}
	if !writeSSEEvent(w, flusher, initial) {
		return
	}
	if snap.Status == "ended" {
		return
	}

	pingTicker := time.NewTicker(20 * time.Second)
	defer pingTicker.Stop()

	ctx := c.Request.Context()
	for {
		select {
		case <-ctx.Done():
			// Reap abnormally disconnected viewers of `live_course` after a short
			// reconnect grace window (voluntary leave/end already updates instantly).
			if snap.Kind == "live_course" && opUserID != "" {
				go reapDisconnectedLiveViewer(meetingID, opUserID)
			}
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if !writeSSEEvent(w, flusher, ev) {
				return
			}
			if ev.Status == "ended" {
				return
			}
		case <-pingTicker.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func reapDisconnectedLiveViewer(meetingID, userID string) {
	time.Sleep(3 * time.Second)
	if meetingEventBroker.isUserConnected(meetingID, userID) {
		return
	}
	meetingStoreMu.Lock()
	cur, exists := meetingStore[meetingID]
	if !exists || cur.Status != "ongoing" || cur.Kind != "live_course" {
		meetingStoreMu.Unlock()
		return
	}
	if _, inRoom := cur.participants[userID]; !inRoom {
		meetingStoreMu.Unlock()
		return
	}
	delete(cur.participants, userID)
	reason := "disconnect"
	if len(cur.participants) == 0 {
		cur.Status = "ended"
		cur.EndTime = time.Now().UnixMilli()
		cur.participants = nil
		reason = "ended"
	}
	meetingStore[meetingID] = cur
	pub := cur.publicCopy()
	meetingStoreMu.Unlock()

	meetingEventBroker.publish(pub, reason)
}
