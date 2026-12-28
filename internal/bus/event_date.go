// Event-date extraction carries the tail of a Telegram topic post from the
// game to the engine as a plain NATS request/reply with JSON payloads. It
// never passes through JetStream: a date probe is answered only in the reply,
// nothing about it is persisted by the broker.
package bus

// EventDateSubject receives event-date extraction requests from the game.
const EventDateSubject = "ai.v1.event_date"

// EventDateRequest carries the finishing part of the post text or caption.
type EventDateRequest struct {
	Text string `json:"text"`
}

// EventDateReply reports one date in the YYYY-MM-DD form plus the verbatim
// fragment holding it. Day and Quote stay empty when the post has no date at
// its end (OK=true); a model or provider failure sets OK=false and Error.
type EventDateReply struct {
	OK    bool   `json:"ok"`
	Day   string `json:"day,omitempty"`
	Quote string `json:"quote,omitempty"`
	Error string `json:"error,omitempty"`
}
