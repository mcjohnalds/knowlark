package main

import (
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const passScore = 85

const maxAttempts = 5

const retryWindow = time.Minute

const localUser = "local"

var intervals = []time.Duration{
	10 * time.Minute,
	24 * time.Hour,
	3 * 24 * time.Hour,
	7 * 24 * time.Hour,
	21 * 24 * time.Hour,
	60 * 24 * time.Hour,
}

type attempt struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
	Score    int    `json:"score"`
	at       time.Time
}

type concept struct {
	id       string
	content  string
	attempts []attempt
	streak   int
	dueAt    time.Time
}

func (c *concept) status(now time.Time) string {
	if c.dueAt.IsZero() || !now.Before(c.dueAt) {
		return "due"
	}
	if c.streak > 0 {
		return "mastered"
	}
	return "scheduled"
}

func (c *concept) schedule(score int, now time.Time) {
	if score >= passScore {
		c.streak++
	} else {
		c.streak = 0
	}
	i := min(c.streak, len(intervals)-1)
	c.dueAt = now.Add(intervals[i])
}

func (c *concept) record(a attempt, now time.Time) {
	a.at = now
	c.attempts = append(c.attempts, a)
	if len(c.attempts) > maxAttempts {
		c.attempts = c.attempts[len(c.attempts)-maxAttempts:]
	}
	c.schedule(a.Score, now)
}

func (c *concept) rescore(score int, now time.Time) {
	last := &c.attempts[len(c.attempts)-1]
	if last.Score >= passScore && c.streak > 0 {
		c.streak--
	}
	last.Score = score
	c.schedule(score, now)
}

type topic struct {
	id       string
	content  string
	concepts map[string]*concept
	order    []string
}

func (t *topic) counts(now time.Time) (due, mastered int) {
	for _, c := range t.concepts {
		switch c.status(now) {
		case "due":
			due++
		case "mastered":
			mastered++
		}
	}
	return due, mastered
}

type user struct {
	topics map[string]*topic
	order  []string
}

func (u *user) topic(id string) *topic {
	return u.topics[id]
}

func (u *user) upsert(id, content string) {
	t := u.topics[id]
	if t == nil {
		t = &topic{id: id, concepts: map[string]*concept{}}
		u.topics[id] = t
		u.order = append(u.order, id)
	}
	t.content = content
}

func (u *user) delete(id string) {
	delete(u.topics, id)
	u.order = remove(u.order, id)
}

func remove(ids []string, id string) []string {
	out := ids[:0]
	for _, x := range ids {
		if x != id {
			out = append(out, x)
		}
	}
	return out
}

type store struct {
	mu    sync.Mutex
	users map[string]*user
}

func newStore() *store {
	return &store{users: map[string]*user{}}
}

func (s *store) caller(req *mcp.CallToolRequest) *user {
	id := localUser
	if req != nil && req.Extra != nil && req.Extra.TokenInfo != nil && req.Extra.TokenInfo.UserID != "" {
		id = req.Extra.TokenInfo.UserID
	}
	u := s.users[id]
	if u == nil {
		u = &user{topics: map[string]*topic{}}
		s.users[id] = u
	}
	return u
}
