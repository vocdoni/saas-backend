package db

import (
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

func TestVotingProcessTakesVotes(t *testing.T) {
	c := qt.New(t)
	now := time.Now()
	for _, tc := range []struct {
		name string
		end  time.Time
		want bool
	}{
		{name: "no end date", want: true},
		{name: "ends later", end: now.Add(time.Hour), want: true},
		{name: "within the grace", end: now.Add(-EndGrace + time.Second), want: true},
		{name: "at the grace", end: now.Add(-EndGrace)},
		{name: "ended", end: now.Add(-time.Hour)},
	} {
		c.Run(tc.name, func(c *qt.C) {
			c.Assert((&VotingProcess{EndDate: tc.end}).TakesVotes(now), qt.Equals, tc.want)
		})
	}
}
