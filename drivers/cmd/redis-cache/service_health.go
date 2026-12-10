package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/go-redis/redis/v8"
	"github.com/honeydipper/honeydipper/v4/drivers/pkg/redisclient"
	"github.com/honeydipper/honeydipper/v4/pkg/dipper"
)

const serviceHealthCAS = `
local current = redis.call('GET', KEYS[1])
if (not current and ARGV[1] == '') or current == ARGV[1] then
  redis.call('SET', KEYS[1], ARGV[2], 'EX', 604800)
  if tonumber(ARGV[3]) < 0 then
    redis.call('ZREM', KEYS[2], KEYS[1])
  else
    redis.call('ZADD', KEYS[2], ARGV[3], KEYS[1])
  end
  return 1
end
return 0
`

const serviceHealthDueIndex = "service-health/due"

const serviceHealthDue = `
local keys = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[1], 'LIMIT', 0, 3)
local incidents = {}
for _, key in ipairs(keys) do
  local raw = redis.call('GET', key)
  if raw then
    local state = cjson.decode(raw)
    table.insert(incidents, state.event.incident_key)
  else
    redis.call('ZREM', KEYS[1], key)
  end
end
if #incidents == 0 then return '[]' end
return cjson.encode(incidents)
`

var healthKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]/[A-Za-z0-9_-]{1,128}$`)
var healthTokenPattern = regexp.MustCompile(`^[A-Za-z0-9-]{16,80}$`)
var healthTimestampPattern = regexp.MustCompile(`^[0-9]{1,20}\.[0-9]{1,10}$`)
var healthFingerprintPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

type healthEvent struct {
	Key            string      `json:"incident_key"`
	Revision       string      `json:"revision"`
	Start          string      `json:"start_time"`
	End            string      `json:"end_time"`
	State          string      `json:"state"`
	Locations      []string    `json:"locations"`
	ScopeUncertain bool        `json:"scope_uncertain"`
	Products       interface{} `json:"products"`
	Title          string      `json:"title"`
	Description    string      `json:"description"`
	Relevant       bool        `json:"relevant"`
}

type healthRequest struct {
	Action      string      `json:"action"`
	Key         string      `json:"incident_key"`
	Event       healthEvent `json:"event"`
	Owner       string      `json:"owner"`
	Cycle       string      `json:"cycle"`
	Revision    string      `json:"revision"`
	Mode        string      `json:"mode"`
	Fingerprint string      `json:"fingerprint"`
	SlackTS     string      `json:"slack_ts"`
}

type healthState struct {
	Event           healthEvent `json:"event"`
	Deadline        int64       `json:"deadline"`
	ClosedAt        int64       `json:"closed_at"`
	NextDue         int64       `json:"next_due"`
	Done            bool        `json:"done"`
	Owner           string      `json:"owner"`
	LeaseUntil      int64       `json:"lease_until"`
	Cycle           string      `json:"cycle"`
	CycleUntil      int64       `json:"cycle_until"`
	ClaimRevision   string      `json:"claim_revision"`
	ClaimFinal      bool        `json:"claim_final"`
	Assessed        string      `json:"assessed"`
	ThreadTS        string      `json:"thread_ts"`
	LastFingerprint string      `json:"last_fingerprint"`
	Pending         string      `json:"pending"`
}

func healthTransition(s *healthState, r healthRequest, now int64) (map[string]interface{}, bool, error) {
	response := map[string]interface{}{"status": "skipped", "done": s.Done}
	fail := func(message string) (map[string]interface{}, bool, error) {
		return nil, false, errors.New(message)
	}
	if !healthKeyPattern.MatchString(r.Key) {
		return fail("invalid Service Health incident identity")
	}
	if r.Action == "ingest" {
		if r.Event.Key != r.Key {
			return fail("invalid Service Health event")
		}
		updated, err := time.Parse(time.RFC3339Nano, r.Event.Revision)
		if err != nil {
			return fail("invalid Service Health revision")
		}
		previous, _ := time.Parse(time.RFC3339Nano, s.Event.Revision)
		changed := false
		if s.Event.Key == "" || updated.After(previous) {
			if s.Event.Key == "" && !r.Event.Relevant {
				return response, false, nil
			}
			reopened := (s.Event.State == "CLOSED" || s.Event.State == "RESOLVED") && r.Event.State == "ACTIVE"
			s.Event = r.Event
			if s.Deadline == 0 || reopened {
				s.Deadline, s.Done = now+6*3600, false
			}
			if r.Event.State == "CLOSED" || r.Event.State == "RESOLVED" {
				if s.ClosedAt == 0 {
					s.ClosedAt, s.Done = now, false
				}
			} else {
				s.ClosedAt = 0
			}
			s.NextDue = now
			response["status"], changed = "accepted", true
		}
		response["done"] = s.Done
		return response, changed, nil
	}
	if s.Event.Key == "" {
		return fail("Service Health incident state is missing")
	}
	if r.Action == "claim" {
		if !healthTokenPattern.MatchString(r.Owner) || !healthTokenPattern.MatchString(r.Cycle) || (r.Mode != "initial" && r.Mode != "followup") {
			return fail("invalid assessment claim")
		}
		limit := s.Deadline
		if s.ClosedAt > 0 {
			limit = s.ClosedAt + 1800
		}
		if s.Done || now >= limit {
			s.Done, response["done"] = true, true
			return response, true, nil
		}
		if r.Mode == "followup" && now < s.NextDue {
			return response, false, nil
		}
		if s.Cycle != "" && s.Cycle != r.Cycle && now < s.CycleUntil {
			response["status"] = "busy"
			return response, false, nil
		}
		if s.Owner != "" && now < s.LeaseUntil {
			response["status"] = "busy"
			return response, false, nil
		}
		if s.Pending != "" {
			s.NextDue = now + 600
			s.Owner, s.LeaseUntil, s.Cycle, s.CycleUntil = "", 0, "", 0
			response["status"] = "blocked"
			return response, true, nil
		}
		if (r.Mode == "initial" && s.Assessed == s.Event.Revision) || (r.Mode == "followup" && now < s.NextDue) {
			return response, false, nil
		}
		s.Owner, s.LeaseUntil, s.ClaimRevision = r.Owner, now+20*60, s.Event.Revision
		s.Cycle, s.CycleUntil = r.Cycle, s.LeaseUntil
		s.ClaimFinal = s.ClosedAt > 0 && now >= s.ClosedAt+600
		response["status"], response["event"], response["owner"] = "claimed", s.Event, s.Owner
		return response, true, nil
	}
	if r.Action == "cooldown" {
		if !healthTokenPattern.MatchString(r.Cycle) {
			return fail("invalid assessment cycle")
		}
		if r.Cycle != s.Cycle {
			response["status"] = "stale"
			return response, false, nil
		}
		if r.Revision == s.Event.Revision && r.Revision == s.ClaimRevision {
			s.NextDue, response["status"] = now+600, "cooldown"
		} else {
			s.NextDue, response["status"] = now, "stale"
		}
		s.Owner, s.LeaseUntil, s.Cycle, s.CycleUntil = "", 0, "", 0
		return response, true, nil
	}
	if !healthTokenPattern.MatchString(r.Owner) || r.Owner != s.Owner {
		return fail("assessment lease is not owned by this workflow")
	}
	if r.Action == "release" {
		s.Owner, s.LeaseUntil = "", 0
		return response, true, nil
	}
	if now >= s.LeaseUntil {
		return fail("assessment lease expired")
	}
	current := r.Revision == s.Event.Revision && r.Revision == s.ClaimRevision
	switch r.Action {
	case "prepare":
		if !current {
			response["status"] = "stale"
			return response, false, nil
		}
		if !healthFingerprintPattern.MatchString(r.Fingerprint) {
			return fail("invalid notification fingerprint")
		}
		if s.Pending != "" {
			return fail("Slack delivery outcome is uncertain; automatic reposting is disabled")
		}
		if r.Fingerprint == s.LastFingerprint {
			response["status"] = "duplicate"
			return response, false, nil
		}
		s.Pending = r.Fingerprint
		response["status"], response["thread_ts"] = "send", s.ThreadTS
	case "delivered":
		if s.Pending == "" || s.Pending != r.Fingerprint || !healthTimestampPattern.MatchString(r.SlackTS) {
			return fail("invalid Slack delivery acknowledgement")
		}
		if s.ThreadTS == "" {
			s.ThreadTS = r.SlackTS
		}
		s.LastFingerprint, s.Pending = s.Pending, ""
		response["status"] = "delivered"
	case "finish":
		if s.Pending != "" {
			return fail("cannot finish an uncertain Slack delivery")
		}
		if current {
			s.Assessed, s.NextDue = r.Revision, now+600
			s.Done = s.ClaimFinal
			response["status"] = "finished"
		} else {
			s.NextDue, response["status"] = now, "stale"
		}
		s.Owner, s.LeaseUntil, s.Cycle, s.CycleUntil = "", 0, "", 0
		response["done"] = s.Done
	default:
		return fail("unsupported Service Health state action")
	}
	return response, true, nil
}

func healthDueAt(state healthState) int64 {
	if state.Done {
		return -1
	}
	due := state.NextDue
	if state.Owner != "" && state.LeaseUntil > due {
		due = state.LeaseUntil
	}
	if state.Cycle != "" && state.CycleUntil > due {
		due = state.CycleUntil
	}
	return due
}

type healthStateClient interface {
	Get(context.Context, string) *redis.StringCmd
	Eval(context.Context, string, []string, ...interface{}) *redis.Cmd
}

func updateHealthState(ctx context.Context, client healthStateClient, r healthRequest) (map[string]interface{}, error) {
	key := fmt.Sprintf("service-health/state/%x", sha256.Sum256([]byte(r.Key)))
	for attempt := 0; attempt < 16; attempt++ {
		previous, err := client.Get(ctx, key).Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return nil, fmt.Errorf("read Service Health state: %w", err)
		}
		var state healthState
		if previous != "" {
			if err := json.Unmarshal([]byte(previous), &state); err != nil {
				return nil, fmt.Errorf("decode Service Health state: %w", err)
			}
		}
		result, changed, err := healthTransition(&state, r, time.Now().Unix())
		if err != nil || !changed {
			return result, err
		}
		encoded, err := json.Marshal(state)
		if err != nil {
			return nil, fmt.Errorf("encode Service Health state: %w", err)
		}
		written, err := client.Eval(ctx, serviceHealthCAS, []string{key, serviceHealthDueIndex}, previous, string(encoded), healthDueAt(state)).Int()
		if err != nil {
			return nil, fmt.Errorf("persist Service Health state: %w", err)
		}
		if written == 1 {
			return result, nil
		}
	}
	return nil, errors.New("Service Health state changed too often; retry this event")
}

func serviceHealth(msg *dipper.Message) {
	msg = dipper.DeserializePayload(msg)
	encoded := dipper.Must(json.Marshal(msg.Payload)).([]byte)
	if len(encoded) > 32768 {
		panic("Service Health request exceeds 32 KiB")
	}
	var request healthRequest
	dipper.Must(json.Unmarshal(encoded, &request))
	ctx, cancel := driver.GetContext(msg)
	defer cancel()
	client := redisclient.NewClient(redisOptions)
	var result map[string]interface{}
	if request.Action == "due" {
		raw := dipper.Must(client.Eval(ctx, serviceHealthDue, []string{serviceHealthDueIndex}, time.Now().Unix()).Text()).(string)
		incidents := []string{}
		dipper.Must(json.Unmarshal([]byte(raw), &incidents))
		if incidents == nil {
			incidents = []string{}
		}
		result = map[string]interface{}{"incidents": incidents}
	} else {
		var err error
		result, err = updateHealthState(ctx, client, request)
		dipper.Must(err)
	}
	msg.Reply <- dipper.Message{Payload: result}
}
