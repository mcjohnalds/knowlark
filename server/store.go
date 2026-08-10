package main

import (
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// passScore is the score at or above which the user has recalled a concept.
const passScore = 85

// maxAttempts is how many attempts a concept keeps before the oldest is dropped.
const maxAttempts = 5

// localUser owns everything when the server runs without auth.
const localUser = "local"

// intervals[n] is how long a concept rests after a streak of n passes.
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
}

type concept struct {
	id       string
	content  string
	attempts []attempt
	// streak counts consecutive passing attempts.
	streak int
	// dueAt is when the concept comes back around.
	dueAt time.Time
}

// status is `due` once the rest interval has elapsed, `mastered` while the user
// is passing, and `scheduled` while they are not.
func (c *concept) status(now time.Time) string {
	if c.dueAt.IsZero() || !now.Before(c.dueAt) {
		return "due"
	}
	if c.streak > 0 {
		return "mastered"
	}
	return "scheduled"
}

// schedule applies a score, growing the rest interval with the streak.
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
	c.attempts = append(c.attempts, a)
	if len(c.attempts) > maxAttempts {
		c.attempts = c.attempts[len(c.attempts)-maxAttempts:]
	}
	c.schedule(a.Score, now)
}

// rescore replaces the score of the most recent attempt.
func (c *concept) rescore(score int, now time.Time) {
	last := &c.attempts[len(c.attempts)-1]
	if last.Score >= passScore && c.streak > 0 {
		c.streak-- // undo the streak the old score earned
	}
	last.Score = score
	c.schedule(score, now)
}

type topic struct {
	id       string
	content  string
	concepts map[string]*concept
	// order keeps concepts in the order they were created.
	order []string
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

// user holds one person's knowledge base.
type user struct {
	topics map[string]*topic
	// order keeps topics in the order they were created.
	order []string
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

// store holds every user's knowledge base in memory, so everything is lost when
// the process exits.
type store struct {
	mu    sync.Mutex
	users map[string]*user
}

func newStore() *store {
	return &store{users: map[string]*user{}}
}

// caller returns the knowledge base of whoever made the request, keyed on the
// user id in the access token. A server running without auth has no token, so
// every caller shares one knowledge base. Callers must hold s.mu.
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
