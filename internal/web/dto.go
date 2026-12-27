package web

import "time"

// EventRow is one stored public event revision shown in the overview and
// chronicle screens.
type EventRow struct {
	MsgID     int64     `json:"msg_id"`
	Rev       int       `json:"rev"`
	Day       string    `json:"day"`
	PostedAt  time.Time `json:"posted_at"`
	Country   string    `json:"country"`
	Origin    string    `json:"origin"`
	Body      string    `json:"body"`
	AuthorID  int64     `json:"author_id"`
	SenderTag string    `json:"sender_tag"`
}

// Player is one author seen in public posts, with the historical tag known at
// their latest message and the current binding state.
type Player struct {
	Author    int64     `json:"author"`
	Tag       string    `json:"tag"`
	Posts     int64     `json:"posts"`
	LastSeen  time.Time `json:"last_seen"`
	Bound     bool      `json:"bound"`
	Countries int       `json:"countries"`
}

// Binding is one active tag→country binding.
type Binding struct {
	Tag     string `json:"tag"`
	Country string `json:"country"`
	Player  int64  `json:"player"`
}
