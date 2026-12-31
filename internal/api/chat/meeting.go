package chat

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/livekit/protocol/auth"
	"github.com/openimsdk/chat/pkg/common/constant"
	"github.com/openimsdk/chat/pkg/common/mctx"
	chatpb "github.com/openimsdk/chat/pkg/protocol/chat"
	constantpb "github.com/openimsdk/protocol/constant"
	"github.com/openimsdk/tools/apiresp"
	"github.com/openimsdk/tools/errs"
	"github.com/openimsdk/tools/log"
)

type meetingRecord struct {
	MeetingID        string `json:"meetingID"`
	Title            string `json:"title"`
	Kind             string `json:"kind"` // "meeting" | "voice_room"
	CreatorUserID    string `json:"creatorUserID"`
	GroupID          string `json:"groupID,omitempty"`
	AccessType       string `json:"accessType"` // "open" | "inviteOnly"
	HasPassword      bool   `json:"hasPassword"`
	password         string
	participants     map[string]struct{}
	ParticipantCount int    `json:"participantCount"`
	MaxParticipants  int    `json:"maxParticipants,omitempty"`
	PlayURL          string `json:"playUrl,omitempty"`
	egressID         string
	Status           string `json:"status"` // "ongoing" | "ended"
	StartTime        int64  `json:"startTime"`
	EndTime          int64  `json:"endTime,omitempty"`
}

func (m meetingRecord) publicCopy() meetingRecord {
	m.password = ""
	m.ParticipantCount = len(m.participants)
	m.participants = nil
	return m
}

var (
	meetingStoreMu sync.RWMutex
	meetingStore   = make(map[string]meetingRecord)
)

func generateMeetingID() string {
	for i := 0; i < 16; i++ {
		n, err := rand.Int(rand.Reader, big.NewInt(900000000))
		if err != nil {
			continue
		}
		id := n.Add(n, big.NewInt(100000000)).String()
		if _, exists := meetingStore[id]; !exists {
			return id
		}
	}
	return time.Now().Format("150405000")
}

const (
	groupRoleOwner               int32  = 100
	groupRoleAdmin               int32  = 60
	largeGroupMeetingThreshold   uint32 = 50
	defaultCourseMaxParticipants int    = 30
	minCourseMaxParticipants     int    = 2
	hardMaxCourseParticipants    int    = 50
)

func (o *Api) canCreateCourse(userID string) bool {
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return false
	}
	if uid == strings.TrimSpace(o.ChatAdminUserID) || uid == strings.TrimSpace(o.ImUserID) {
		return true
	}
	raw := strings.TrimSpace(os.Getenv("COURSE_CREATOR_USER_IDS"))
	if raw == "" {
		return false
	}
	if raw == "*" {
		return true
	}
	for _, part := range strings.Split(raw, ",") {
		if strings.TrimSpace(part) == uid {
			return true
		}
	}
	return false
}

// POST /meeting/course_permission
func (o *Api) GetCoursePermission(c *gin.Context) {
	opUserID := c.GetString(constant.RpcOpUserID)
	apiresp.GinSuccess(c, gin.H{
		"canCreateCourse":      o.canCreateCourse(opUserID),
		"defaultMaxParticipants": defaultCourseMaxParticipants,
		"maxParticipantsLimit": hardMaxCourseParticipants,
	})
}

func isGroupAdminOrOwner(roleLevel int32) bool {
	return roleLevel == groupRoleOwner || roleLevel == groupRoleAdmin
}

func (o *Api) getGroupRoleAndCount(c *gin.Context, groupID, userID string) (int32, uint32, error) {
	imToken, err := o.imApiCaller.ImAdminTokenWithDefaultAdmin(c)
	if err != nil {
		return 0, 0, err
	}
	apiCtx := mctx.WithApiToken(c, imToken)
	members, err := o.imApiCaller.GetGroupMembersInfo(apiCtx, groupID, []string{userID})
	if err != nil {
		return 0, 0, err
	}
	if len(members) == 0 {
		return 0, 0, errs.ErrNoPermission.WrapMsg("您不是该群成员")
	}
	groups, err := o.imApiCaller.FindGroupInfo(apiCtx, []string{groupID})
	if err != nil {
		return 0, 0, err
	}
	var memberCount uint32
	if len(groups) > 0 {
		memberCount = groups[0].MemberCount
	}
	return members[0].RoleLevel, memberCount, nil
}

func newLiveEventCtx(prefix string) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	opID := fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	ctx = context.WithValue(ctx, constantpb.OperationID, opID)
	return ctx, cancel
}

func (o *Api) broadcastGroupLiveEvent(sendID string, rec meetingRecord) {
	if rec.GroupID == "" {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.ZError(context.Background(), "broadcastGroupLiveEvent panic recovered", errs.New("panic"), "recover", r, "groupID", rec.GroupID, "meetingID", rec.MeetingID)
		}
	}()
	payload, err := json.Marshal(map[string]any{
		"customType": 904,
		"data": map[string]any{
			"groupID":          rec.GroupID,
			"meetingID":        rec.MeetingID,
			"title":            rec.Title,
			"kind":             rec.Kind,
			"status":           rec.Status,
			"creatorUserID":    rec.CreatorUserID,
			"startTime":        rec.StartTime,
			"participantCount": rec.ParticipantCount,
		},
	})
	if err != nil {
		log.ZError(context.Background(), "broadcastGroupLiveEvent marshal failed", err, "groupID", rec.GroupID, "meetingID", rec.MeetingID)
		return
	}
	ctx, cancel := newLiveEventCtx("live_evt")
	defer cancel()
	imToken, err := o.imApiCaller.ImAdminTokenWithDefaultAdmin(ctx)
	if err != nil {
		log.ZError(ctx, "broadcastGroupLiveEvent get admin token failed", err, "groupID", rec.GroupID, "meetingID", rec.MeetingID)
		return
	}
	if err := o.imApiCaller.SendGroupOnlineCustomMsg(mctx.WithApiToken(ctx, imToken), sendID, rec.GroupID, string(payload)); err != nil {
		log.ZError(ctx, "broadcastGroupLiveEvent send failed", err, "groupID", rec.GroupID, "meetingID", rec.MeetingID, "status", rec.Status)
	}
}

func (o *Api) broadcastGroupLiveTip(sendID string, rec meetingRecord, event string) {
	if rec.GroupID == "" {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.ZError(context.Background(), "broadcastGroupLiveTip panic recovered", errs.New("panic"), "recover", r, "groupID", rec.GroupID, "meetingID", rec.MeetingID)
		}
	}()
	kindLabel := "视频会议"
	if rec.Kind == "voice_room" {
		kindLabel = "语音房"
	}
	action := ""
	switch event {
	case "start":
		action = "发起了"
	case "end":
		action = "结束了"
	default:
		return
	}
	ctx, cancel := newLiveEventCtx("live_tip")
	defer cancel()
	imToken, err := o.imApiCaller.ImAdminTokenWithDefaultAdmin(ctx)
	if err != nil {
		log.ZError(ctx, "broadcastGroupLiveTip get admin token failed", err, "groupID", rec.GroupID, "meetingID", rec.MeetingID)
		return
	}
	apiCtx := mctx.WithApiToken(ctx, imToken)
	displayName := sendID
	if members, err := o.imApiCaller.GetGroupMembersInfo(apiCtx, rec.GroupID, []string{sendID}); err == nil && len(members) > 0 && strings.TrimSpace(members[0].Nickname) != "" {
		displayName = strings.TrimSpace(members[0].Nickname)
	}
	text := displayName + " " + action + kindLabel
	payload, err := json.Marshal(map[string]any{
		"customType": 905,
		"data": map[string]any{
			"text":          text,
			"groupID":       rec.GroupID,
			"meetingID":     rec.MeetingID,
			"title":         rec.Title,
			"kind":          rec.Kind,
			"event":         event,
			"creatorUserID": rec.CreatorUserID,
			"startTime":     rec.StartTime,
		},
	})
	if err != nil {
		log.ZError(ctx, "broadcastGroupLiveTip marshal failed", err, "groupID", rec.GroupID, "meetingID", rec.MeetingID)
		return
	}
	if err := o.imApiCaller.SendGroupCustomTip(apiCtx, sendID, rec.GroupID, string(payload), text); err != nil {
		log.ZError(ctx, "broadcastGroupLiveTip send failed", err, "groupID", rec.GroupID, "meetingID", rec.MeetingID, "event", event)
	}
}

// POST /meeting/create
func (o *Api) CreateMeeting(c *gin.Context) {
	var req struct {
		Title           string `json:"title"`
		Kind            string `json:"kind"`
		GroupID         string `json:"groupID"`
		Password        string `json:"password"`
		AccessType      string `json:"accessType"`
		MaxParticipants int    `json:"maxParticipants"`
		PlayURL         string `json:"playUrl"`
		ForceReplace    bool   `json:"forceReplace"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		apiresp.GinError(c, errs.ErrArgs.WrapMsg(err.Error()))
		return
	}
	opUserID := c.GetString(constant.RpcOpUserID)
	if opUserID == "" {
		apiresp.GinError(c, errs.ErrNoPermission.WrapMsg("missing userID"))
		return
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "视频会议"
	}
	accessType := strings.TrimSpace(req.AccessType)
	if accessType == "" {
		accessType = "open"
	}
	kind := strings.TrimSpace(req.Kind)
	switch kind {
	case "voice_room", "course", "live_course":
	default:
		kind = "meeting"
	}
	password := strings.TrimSpace(req.Password)
	groupID := strings.TrimSpace(req.GroupID)
	maxParticipants := 0
	playURL := ""
	if kind == "course" {
		// Small-class courses are global (not bound to a group) and allowlisted.
		groupID = ""
		password = ""
		if !o.canCreateCourse(opUserID) {
			apiresp.GinError(c, errs.ErrNoPermission.WrapMsg("仅管理员或白名单账号可发起视频会议"))
			return
		}
		maxParticipants = req.MaxParticipants
		if maxParticipants <= 0 {
			maxParticipants = defaultCourseMaxParticipants
		}
		if maxParticipants < minCourseMaxParticipants {
			maxParticipants = minCourseMaxParticipants
		}
		if maxParticipants > hardMaxCourseParticipants {
			maxParticipants = hardMaxCourseParticipants
		}
	} else if kind == "live_course" {
		// Large one-way live courses are global, allowlisted, and unlimited in viewer count.
		groupID = ""
		password = ""
		if !o.canCreateCourse(opUserID) {
			apiresp.GinError(c, errs.ErrNoPermission.WrapMsg("仅管理员或白名单账号可发起公开直播"))
			return
		}
		if title == "视频会议" {
			title = "公开直播"
		}
		playURL = strings.TrimSpace(req.PlayURL)
		if playURL == "" {
			playURL = strings.TrimSpace(os.Getenv("LIVE_COURSE_DEFAULT_PLAY_URL"))
		}
	}

	if groupID != "" {
		roleLevel, memberCount, err := o.getGroupRoleAndCount(c, groupID, opUserID)
		if err != nil {
			apiresp.GinError(c, err)
			return
		}
		if kind == "voice_room" && !isGroupAdminOrOwner(roleLevel) {
			apiresp.GinError(c, errs.ErrNoPermission.WrapMsg("仅群主或管理员可发起语音房"))
			return
		}
		if kind == "meeting" && memberCount > largeGroupMeetingThreshold && !isGroupAdminOrOwner(roleLevel) {
			apiresp.GinError(c, errs.ErrNoPermission.WrapMsg("超过 50 人的群仅群主或管理员可发起会议"))
			return
		}
		if req.ForceReplace && !isGroupAdminOrOwner(roleLevel) {
			apiresp.GinError(c, errs.ErrNoPermission.WrapMsg("仅群主或管理员可替换当前房间"))
			return
		}
	}

	// Fail fast before requesting a LiveKit token if a non-replace conflict already exists.
	meetingStoreMu.RLock()
	if groupID != "" && !req.ForceReplace {
		for _, existing := range meetingStore {
			if existing.GroupID == groupID && existing.Status == "ongoing" {
				label := "视频会议"
				if existing.Kind == "voice_room" {
					label = "语音房"
				}
				meetingStoreMu.RUnlock()
				apiresp.GinError(c, errs.ErrArgs.WrapMsg("当前群已有进行中的"+label))
				return
			}
		}
	}
	meetingID := generateMeetingID()
	meetingStoreMu.RUnlock()

	var serverURL, token string
	if kind != "live_course" || playURL == "" {
		tokenResp, err := o.chatClient.GetTokenForVideoMeeting(c, &chatpb.GetTokenForVideoMeetingReq{
			Room:     meetingID,
			Identity: opUserID,
		})
		if err != nil {
			apiresp.GinError(c, err)
			return
		}
		serverURL = tokenResp.ServerUrl
		token = tokenResp.Token
	}

	now := time.Now().UnixMilli()
	var replaced []meetingRecord
	meetingStoreMu.Lock()
	if groupID != "" {
		for id, existing := range meetingStore {
			if existing.GroupID != groupID || existing.Status != "ongoing" {
				continue
			}
			if !req.ForceReplace {
				label := "视频会议"
				if existing.Kind == "voice_room" {
					label = "语音房"
				}
				meetingStoreMu.Unlock()
				apiresp.GinError(c, errs.ErrArgs.WrapMsg("当前群已有进行中的"+label))
				return
			}
			existing.Status = "ended"
			existing.EndTime = now
			meetingStore[id] = existing
			replaced = append(replaced, existing.publicCopy())
		}
	}
	if _, exists := meetingStore[meetingID]; exists {
		meetingID = generateMeetingID()
	}
	rec := meetingRecord{
		MeetingID:     meetingID,
		Title:         title,
		Kind:          kind,
		CreatorUserID: opUserID,
		GroupID:       groupID,
		AccessType:    accessType,
		HasPassword:   password != "",
		password:      password,
		participants:     map[string]struct{}{opUserID: {}},
		MaxParticipants:  maxParticipants,
		PlayURL:          playURL,
		Status:           "ongoing",
		StartTime:     now,
	}
	meetingStore[meetingID] = rec
	meetingStoreMu.Unlock()

	if kind == "live_course" && playURL == "" {
		if eCfg, ok := loadEgressConfig(); ok {
			go func(id string) {
				egressID, hlsURL, err := startLiveCourseEgress(context.Background(), eCfg, id)
				if err != nil {
					log.ZError(context.Background(), "startLiveCourseEgress failed; keeping direct LiveKit fallback", err, "meetingID", id)
					return
				}
				meetingStoreMu.Lock()
				if cur, exists := meetingStore[id]; exists && cur.Status == "ongoing" {
					cur.egressID = egressID
					cur.PlayURL = hlsURL
					meetingStore[id] = cur
				} else {
					go stopLiveCourseEgress(eCfg, egressID)
				}
				meetingStoreMu.Unlock()
			}(meetingID)
		}
	}

	if groupID != "" {
		pub := rec.publicCopy()
		go func() {
			for _, old := range replaced {
				o.broadcastGroupLiveEvent(opUserID, old)
				o.broadcastGroupLiveTip(opUserID, old, "end")
			}
			o.broadcastGroupLiveEvent(opUserID, pub)
			o.broadcastGroupLiveTip(opUserID, pub, "start")
		}()
	}

	apiresp.GinSuccess(c, gin.H{
		"meeting": rec.publicCopy(),
		"liveURL": serverURL,
		"token":   token,
	})
}

// POST /meeting/join
func (o *Api) JoinMeeting(c *gin.Context) {
	var req struct {
		MeetingID string `json:"meetingID"`
		Password  string `json:"password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		apiresp.GinError(c, errs.ErrArgs.WrapMsg(err.Error()))
		return
	}
	meetingID := strings.ReplaceAll(strings.TrimSpace(req.MeetingID), " ", "")
	if meetingID == "" {
		apiresp.GinError(c, errs.ErrArgs.WrapMsg("meetingID is required"))
		return
	}
	opUserID := c.GetString(constant.RpcOpUserID)
	if opUserID == "" {
		apiresp.GinError(c, errs.ErrNoPermission.WrapMsg("missing userID"))
		return
	}

	meetingStoreMu.RLock()
	rec, ok := meetingStore[meetingID]
	meetingStoreMu.RUnlock()
	if !ok {
		apiresp.GinError(c, errs.ErrRecordNotFound.WrapMsg("会议不存在"))
		return
	}
	if rec.Status == "ended" {
		apiresp.GinError(c, errs.ErrArgs.WrapMsg("会议已结束"))
		return
	}
	if rec.password != "" && rec.password != strings.TrimSpace(req.Password) {
		apiresp.GinError(c, errs.ErrNoPermission.WrapMsg("入会密码错误"))
		return
	}
	if rec.GroupID != "" {
		if _, _, err := o.getGroupRoleAndCount(c, rec.GroupID, opUserID); err != nil {
			apiresp.GinError(c, err)
			return
		}
	}
	// Fail fast before issuing a LiveKit token if the room is already full
	// (an already-joined user reconnecting is always allowed).
	meetingStoreMu.RLock()
	curCheck, okCheck := meetingStore[meetingID]
	isFull := okCheck && curCheck.Status == "ongoing" &&
		curCheck.MaxParticipants > 0 &&
		len(curCheck.participants) >= curCheck.MaxParticipants
	if isFull {
		if _, alreadyIn := curCheck.participants[opUserID]; alreadyIn {
			isFull = false
		}
	}
	meetingStoreMu.RUnlock()
	if isFull {
		apiresp.GinError(c, errs.ErrNoPermission.WrapMsg(fmt.Sprintf("会议人数已满（%d/%d）", curCheck.MaxParticipants, curCheck.MaxParticipants)))
		return
	}

	var joinServerURL, joinToken string
	if rec.Kind != "live_course" || rec.PlayURL == "" {
		tokenResp, err := o.chatClient.GetTokenForVideoMeeting(c, &chatpb.GetTokenForVideoMeetingReq{
			Room:     meetingID,
			Identity: opUserID,
		})
		if err != nil {
			apiresp.GinError(c, err)
			return
		}
		joinServerURL = tokenResp.ServerUrl
		joinToken = tokenResp.Token
	}

	meetingStoreMu.Lock()
	cur, ok := meetingStore[meetingID]
	var joinedPub meetingRecord
	if ok && cur.Status == "ongoing" {
		if cur.participants == nil {
			cur.participants = make(map[string]struct{})
		}
		if _, alreadyIn := cur.participants[opUserID]; !alreadyIn &&
			cur.MaxParticipants > 0 &&
			len(cur.participants) >= cur.MaxParticipants {
			maxP := cur.MaxParticipants
			meetingStoreMu.Unlock()
			apiresp.GinError(c, errs.ErrNoPermission.WrapMsg(fmt.Sprintf("会议人数已满（%d/%d）", maxP, maxP)))
			return
		}
		cur.participants[opUserID] = struct{}{}
		meetingStore[meetingID] = cur
		joinedPub = cur.publicCopy()
	} else {
		joinedPub = rec.publicCopy()
	}
	meetingStoreMu.Unlock()

	if joinedPub.GroupID != "" && joinedPub.Status == "ongoing" {
		go o.broadcastGroupLiveEvent(opUserID, joinedPub)
	}
	if joinedPub.Status == "ongoing" {
		meetingEventBroker.publish(joinedPub, "join")
	}

	apiresp.GinSuccess(c, gin.H{
		"meeting": joinedPub,
		"liveURL": joinServerURL,
		"token":   joinToken,
	})
}

// POST /meeting/leave
func (o *Api) LeaveMeeting(c *gin.Context) {
	var req struct {
		MeetingID string `json:"meetingID"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		apiresp.GinError(c, errs.ErrArgs.WrapMsg(err.Error()))
		return
	}
	meetingID := strings.ReplaceAll(strings.TrimSpace(req.MeetingID), " ", "")
	opUserID := c.GetString(constant.RpcOpUserID)
	if meetingID == "" || opUserID == "" {
		apiresp.GinError(c, errs.ErrArgs.WrapMsg("meetingID and userID are required"))
		return
	}

	meetingStoreMu.RLock()
	rec, ok := meetingStore[meetingID]
	meetingStoreMu.RUnlock()
	if !ok {
		apiresp.GinSuccess(c, gin.H{"ok": true})
		return
	}
	if rec.GroupID != "" {
		if _, _, err := o.getGroupRoleAndCount(c, rec.GroupID, opUserID); err != nil {
			apiresp.GinError(c, err)
			return
		}
	}
	meetingStoreMu.Lock()
	var leftPub meetingRecord
	var autoEnded bool
	if cur, exists := meetingStore[meetingID]; exists && cur.Status == "ongoing" {
		delete(cur.participants, opUserID)
		if len(cur.participants) == 0 ||
			(cur.Kind == "course" && opUserID == cur.CreatorUserID) {
			cur.Status = "ended"
			cur.EndTime = time.Now().UnixMilli()
			cur.participants = nil
			autoEnded = true
		}
		meetingStore[meetingID] = cur
		leftPub = cur.publicCopy()
	}
	meetingStoreMu.Unlock()
	if leftPub.GroupID != "" {
		o.broadcastMeetingStateChange(opUserID, leftPub, autoEnded)
	}
	if leftPub.MeetingID != "" {
		reason := "leave"
		if autoEnded {
			reason = "ended"
		}
		meetingEventBroker.publish(leftPub, reason)
	}
	apiresp.GinSuccess(c, gin.H{"ok": true})
}

func (o *Api) broadcastMeetingStateChange(sendID string, pub meetingRecord, ended bool) {
	if pub.GroupID == "" {
		return
	}
	if ended {
		go func() {
			o.broadcastGroupLiveEvent(sendID, pub)
			o.broadcastGroupLiveTip(sendID, pub, "end")
		}()
	} else if pub.Status == "ongoing" {
		go o.broadcastGroupLiveEvent(sendID, pub)
	}
}

const maxLiveKitWebhookBodyBytes = 1 << 20

// POST /meeting/livekit/webhook
// Receives LiveKit room/participant webhooks so abnormal disconnects
// (app kill, network drop, crash) still update participantCount and
// auto-end empty rooms immediately.
// When LIVEKIT_WEBHOOK_API_KEY and LIVEKIT_WEBHOOK_API_SECRET are configured,
// the request JWT and body SHA-256 checksum are verified via LiveKit's verifier.
func (o *Api) LiveKitWebhook(c *gin.Context) {
	defer c.Request.Body.Close()
	rawBody, err := io.ReadAll(io.LimitReader(c.Request.Body, maxLiveKitWebhookBodyBytes))
	if err != nil {
		apiresp.GinError(c, errs.ErrArgs.WrapMsg(err.Error()))
		return
	}

	apiKey := strings.TrimSpace(os.Getenv("LIVEKIT_WEBHOOK_API_KEY"))
	apiSecret := strings.TrimSpace(os.Getenv("LIVEKIT_WEBHOOK_API_SECRET"))
	if apiKey != "" && apiSecret != "" {
		authHeader := strings.TrimSpace(c.GetHeader("Authorization"))
		if authHeader == "" {
			apiresp.GinError(c, errs.ErrNoPermission.WrapMsg("missing livekit webhook authorization"))
			return
		}
		verifier, err := auth.ParseAPIToken(authHeader)
		if err != nil || verifier.APIKey() != apiKey {
			log.ZWarn(c, "LiveKitWebhook token parse failed", err)
			apiresp.GinError(c, errs.ErrNoPermission.WrapMsg("invalid livekit webhook signature"))
			return
		}
		claims, err := verifier.Verify(apiSecret)
		if err != nil {
			log.ZWarn(c, "LiveKitWebhook token verify failed", err)
			apiresp.GinError(c, errs.ErrNoPermission.WrapMsg("invalid livekit webhook signature"))
			return
		}
		sum := sha256.Sum256(rawBody)
		bodyHash := base64.StdEncoding.EncodeToString(sum[:])
		if subtle.ConstantTimeCompare([]byte(claims.Sha256), []byte(bodyHash)) != 1 {
			log.ZWarn(c, "LiveKitWebhook checksum mismatch", errs.New("sha256 mismatch"))
			apiresp.GinError(c, errs.ErrNoPermission.WrapMsg("invalid livekit webhook checksum"))
			return
		}
	}

	var evt struct {
		Event string `json:"event"`
		Room  struct {
			Name string `json:"name"`
		} `json:"room"`
		Participant struct {
			Identity string `json:"identity"`
		} `json:"participant"`
	}
	if err := json.Unmarshal(rawBody, &evt); err != nil {
		apiresp.GinError(c, errs.ErrArgs.WrapMsg(err.Error()))
		return
	}
	meetingID := strings.TrimSpace(evt.Room.Name)
	identity := strings.TrimSpace(evt.Participant.Identity)
	if meetingID == "" {
		apiresp.GinSuccess(c, gin.H{"ok": true})
		return
	}

	meetingStoreMu.Lock()
	cur, ok := meetingStore[meetingID]
	if !ok || cur.Status != "ongoing" {
		meetingStoreMu.Unlock()
		apiresp.GinSuccess(c, gin.H{"ok": true})
		return
	}

	var pub meetingRecord
	var changed bool
	var ended bool
	switch evt.Event {
	case "participant_joined":
		if identity != "" {
			if cur.participants == nil {
				cur.participants = make(map[string]struct{})
			}
			if _, exists := cur.participants[identity]; !exists {
				cur.participants[identity] = struct{}{}
				meetingStore[meetingID] = cur
				pub = cur.publicCopy()
				changed = true
			}
		}
	case "participant_left":
		if identity != "" {
			if _, exists := cur.participants[identity]; exists {
				delete(cur.participants, identity)
				if len(cur.participants) == 0 {
					cur.Status = "ended"
					cur.EndTime = time.Now().UnixMilli()
					cur.participants = nil
					ended = true
				}
				meetingStore[meetingID] = cur
				pub = cur.publicCopy()
				changed = true
			}
		}
	case "room_finished":
		cur.Status = "ended"
		cur.EndTime = time.Now().UnixMilli()
		cur.participants = nil
		meetingStore[meetingID] = cur
		pub = cur.publicCopy()
		changed = true
		ended = true
	}
	meetingStoreMu.Unlock()

	if changed {
		reason := evt.Event
		if ended {
			reason = "ended"
		}
		meetingEventBroker.publish(pub, reason)
		if pub.GroupID != "" {
			sendID := identity
			if sendID == "" {
				sendID = pub.CreatorUserID
			}
			o.broadcastMeetingStateChange(sendID, pub, ended)
		}
	}
	apiresp.GinSuccess(c, gin.H{"ok": true, "event": evt.Event})
}

// POST /meeting/info
func (o *Api) GetMeetingInfo(c *gin.Context) {
	var req struct {
		MeetingID string `json:"meetingID"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		apiresp.GinError(c, errs.ErrArgs.WrapMsg(err.Error()))
		return
	}
	meetingID := strings.ReplaceAll(strings.TrimSpace(req.MeetingID), " ", "")
	if meetingID == "" {
		apiresp.GinError(c, errs.ErrArgs.WrapMsg("meetingID is required"))
		return
	}

	meetingStoreMu.RLock()
	rec, ok := meetingStore[meetingID]
	meetingStoreMu.RUnlock()
	if !ok {
		apiresp.GinError(c, errs.ErrRecordNotFound.WrapMsg("会议不存在"))
		return
	}
	opUserID := c.GetString(constant.RpcOpUserID)
	if rec.GroupID != "" {
		if _, _, err := o.getGroupRoleAndCount(c, rec.GroupID, opUserID); err != nil {
			apiresp.GinError(c, err)
			return
		}
	}
	apiresp.GinSuccess(c, rec.publicCopy())
}

// POST /meeting/list
func (o *Api) ListMeetings(c *gin.Context) {
	var req struct {
		Kind    string `json:"kind"`    // "" | "meeting" | "voice_room"
		GroupID string `json:"groupID"` // optional group filter
	}
	_ = c.ShouldBindJSON(&req)
	kindFilter := strings.TrimSpace(req.Kind)
	groupFilter := strings.TrimSpace(req.GroupID)

	meetingStoreMu.RLock()
	list := make([]meetingRecord, 0)
	for _, rec := range meetingStore {
		if rec.Status != "ongoing" || rec.AccessType == "inviteOnly" {
			continue
		}
		recKind := rec.Kind
		if recKind == "" {
			recKind = "meeting"
		}
		if kindFilter != "" && recKind != kindFilter {
			continue
		}
		if groupFilter != "" && rec.GroupID != groupFilter {
			continue
		}
		pub := rec.publicCopy()
		pub.Kind = recKind
		list = append(list, pub)
	}
	meetingStoreMu.RUnlock()

	sort.Slice(list, func(i, j int) bool {
		return list[i].StartTime > list[j].StartTime
	})

	apiresp.GinSuccess(c, gin.H{
		"meetings": list,
	})
}

// POST /meeting/end
func (o *Api) EndMeeting(c *gin.Context) {
	var req struct {
		MeetingID string `json:"meetingID"`
		Force     bool   `json:"force"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		apiresp.GinError(c, errs.ErrArgs.WrapMsg(err.Error()))
		return
	}
	meetingID := strings.ReplaceAll(strings.TrimSpace(req.MeetingID), " ", "")
	opUserID := c.GetString(constant.RpcOpUserID)

	meetingStoreMu.Lock()
	rec, ok := meetingStore[meetingID]
	if !ok {
		meetingStoreMu.Unlock()
		apiresp.GinError(c, errs.ErrRecordNotFound.WrapMsg("会议不存在"))
		return
	}
	if rec.CreatorUserID != opUserID {
		if rec.GroupID == "" {
			meetingStoreMu.Unlock()
			apiresp.GinError(c, errs.ErrNoPermission.WrapMsg("仅主持人可结束"))
			return
		}
		groupID := rec.GroupID
		meetingStoreMu.Unlock()
		roleLevel, _, err := o.getGroupRoleAndCount(c, groupID, opUserID)
		if err != nil {
			apiresp.GinError(c, err)
			return
		}
		if !isGroupAdminOrOwner(roleLevel) {
			apiresp.GinError(c, errs.ErrNoPermission.WrapMsg("仅主持人或群管理员可结束"))
			return
		}
		meetingStoreMu.Lock()
		rec, ok = meetingStore[meetingID]
		if !ok {
			meetingStoreMu.Unlock()
			apiresp.GinError(c, errs.ErrRecordNotFound.WrapMsg("会议不存在"))
			return
		}
	}
	endedEgressID := rec.egressID
	rec.egressID = ""
	rec.Status = "ended"
	rec.EndTime = time.Now().UnixMilli()
	rec.participants = nil
	meetingStore[meetingID] = rec
	meetingStoreMu.Unlock()

	if endedEgressID != "" {
		if eCfg, ok := loadEgressConfig(); ok {
			go stopLiveCourseEgress(eCfg, endedEgressID)
		}
	}

	endPub := rec.publicCopy()
	meetingEventBroker.publish(endPub, "ended")
	if endPub.GroupID != "" {
		go func() {
			o.broadcastGroupLiveEvent(opUserID, endPub)
			o.broadcastGroupLiveTip(opUserID, endPub, "end")
		}()
	}

	apiresp.GinSuccess(c, endPub)
}
