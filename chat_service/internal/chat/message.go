package chat

// AttachmentType identifies the kind of media attached to a message.
type AttachmentType string

const (
	AttachmentImage AttachmentType = "image"
	AttachmentVideo AttachmentType = "video"
)

// Attachment references media hosted elsewhere (e.g. object storage). This
// service relays the reference only — it does not accept file uploads or
// serve the underlying bytes.
type Attachment struct {
	Type     AttachmentType `json:"type"`
	URL      string         `json:"url"`
	MimeType string         `json:"mime_type,omitempty"`
}

func (a *Attachment) valid() bool {
	if a == nil || a.URL == "" {
		return false
	}
	switch a.Type {
	case AttachmentImage, AttachmentVideo:
		return true
	default:
		return false
	}
}

// incomingMessage is the payload a client sends over the socket. A message
// carries text, an attachment, or both, but not neither.
type incomingMessage struct {
	Body       string      `json:"body,omitempty"`
	Attachment *Attachment `json:"attachment,omitempty"`
}

// outgoingMessage is the envelope a client receives over the socket.
type outgoingMessage struct {
	Type       string      `json:"type"`
	From       string      `json:"from"`
	Body       string      `json:"body,omitempty"`
	Attachment *Attachment `json:"attachment,omitempty"`
	Ts         int64       `json:"ts"`
}

// frameEnvelope is used to sniff a frame's "type" before decoding it fully,
// so readPump can route between chat messages and read receipts.
type frameEnvelope struct {
	Type string `json:"type"`
}

// errorMessage is sent back to a client whose frame was rejected, so a
// malformed send is never silently swallowed.
type errorMessage struct {
	Type   string `json:"type"`
	Error  string `json:"error"`
	Detail string `json:"detail,omitempty"`
}

// readReceipt marks the timestamp up to which a client has read its peer's
// messages. A client sends it with Type only ("read") and ReadTs; the
// server fills From before relaying it to the other participant.
type readReceipt struct {
	Type   string `json:"type"`
	From   string `json:"from,omitempty"`
	ReadTs int64  `json:"read_ts"`
}
