package imapi

import "github.com/openimsdk/protocol/sdkws"

// SendSingleMsgReq defines the structure for sending a message to multiple recipients.
type SendSingleMsgReq struct {
	// groupMsg should appoint sendID
	SendID          string                 `json:"sendID"`
	Content         string                 `json:"content" binding:"required"`
	OfflinePushInfo *sdkws.OfflinePushInfo `json:"offlinePushInfo"`
	Ex              string                 `json:"ex"`
}
type SendSingleMsgResp struct{}

// SendGroupMsgReq defines a minimal payload for OpenIM POST /msg/send_msg.
type SendGroupMsgReq struct {
	SendID       string          `json:"sendID"`
	GroupID      string          `json:"groupID"`
	Content      map[string]any  `json:"content"`
	ContentType  int32           `json:"contentType"`
	SessionType  int32           `json:"sessionType"`
	IsOnlineOnly bool            `json:"isOnlineOnly"`
	Options      map[string]bool `json:"options,omitempty"`
}

type SendGroupMsgResp struct{}
