package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"
	"github.com/honeydipper/honeydipper/v4/drivers/pkg/redisclient"
	"github.com/stretchr/testify/require"
)

const healthTestKey = "example-project/incident-1"
const healthTestOwner = "11111111-1111-1111-1111-111111111111"
const healthTestCycle = "22222222-2222-2222-2222-222222222222"
const healthTestFingerprint = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func healthTestIngest() healthRequest {
	return healthRequest{Action: "ingest", Key: healthTestKey,
		Event: healthEvent{Key: healthTestKey, Revision: "2026-12-08T16:39:02Z", State: "ACTIVE", Relevant: true}}
}

func healthTestApply(t *testing.T, state *healthState, request healthRequest, now int64) map[string]interface{} {
	t.Helper()
	result, _, err := healthTransition(state, request, now)
	require.NoError(t, err)
	return result
}

func healthTestClaim() healthRequest {
	return healthRequest{Action: "claim", Key: healthTestKey, Owner: healthTestOwner, Cycle: healthTestCycle, Mode: "initial"}
}

func healthTestOwned(action string, state *healthState) healthRequest {
	return healthRequest{Action: action, Key: healthTestKey, Owner: healthTestOwner, Cycle: healthTestCycle,
		Revision: state.Event.Revision, Fingerprint: healthTestFingerprint}
}

func TestServiceHealthDuplicateAndStaleEvents(t *testing.T) {
	var state healthState
	r := healthTestIngest()
	first := healthTestApply(t, &state, r, 1000)
	require.Equal(t, "accepted", first["status"])
	duplicate := healthTestApply(t, &state, r, 1001)
	require.Equal(t, "skipped", duplicate["status"])
	r.Event.Revision = "2026-12-08T16:38:00Z"
	require.Equal(t, "skipped", healthTestApply(t, &state, r, 1002)["status"])
	require.Equal(t, "2026-12-08T16:39:02Z", state.Event.Revision)
}

func TestServiceHealthProjectScopedIncidentKeys(t *testing.T) {
	for _, key := range []string{"example-project/incident-1", "another-project/incident_2", "demo-1/event"} {
		t.Run(key, func(t *testing.T) {
			var state healthState
			request := healthTestIngest()
			request.Key, request.Event.Key = key, key
			require.Equal(t, "accepted", healthTestApply(t, &state, request, 1000)["status"])
		})
	}
	for _, key := range []string{"EXAMPLE-project/event", "tiny/event", "example-project/", "example-project/../event"} {
		t.Run(key, func(t *testing.T) {
			var state healthState
			request := healthTestIngest()
			request.Key, request.Event.Key = key, key
			_, _, err := healthTransition(&state, request, 1000)
			require.ErrorContains(t, err, "invalid Service Health incident identity")
		})
	}
}

func TestServiceHealthOneAssessmentAndLatestRevision(t *testing.T) {
	var state healthState
	healthTestApply(t, &state, healthTestIngest(), 1000)
	require.Equal(t, "claimed", healthTestApply(t, &state, healthTestClaim(), 1000)["status"])
	other := healthTestClaim()
	other.Owner = "33333333-3333-3333-3333-333333333333"
	require.Equal(t, "busy", healthTestApply(t, &state, other, 1001)["status"])
	oldRevision := state.Event.Revision
	closed := healthTestIngest()
	closed.Event.State, closed.Event.Revision = "CLOSED", "2026-12-08T16:53:24.554613Z"
	healthTestApply(t, &state, closed, 1002)
	prepare := healthTestOwned("prepare", &state)
	prepare.Revision = oldRevision
	require.Equal(t, "stale", healthTestApply(t, &state, prepare, 1003)["status"])
	finish := healthTestOwned("finish", &state)
	finish.Revision = oldRevision
	require.Equal(t, "stale", healthTestApply(t, &state, finish, 1004)["status"])
	latest := healthTestApply(t, &state, healthTestClaim(), 1005)
	require.Equal(t, "CLOSED", latest["event"].(healthEvent).State)
	require.False(t, state.ClaimFinal)
}

func TestServiceHealthTenMinuteFollowupAndFinalClosureCheck(t *testing.T) {
	var state healthState
	healthTestApply(t, &state, healthTestIngest(), 1000)
	healthTestApply(t, &state, healthTestClaim(), 1000)
	healthTestApply(t, &state, healthTestOwned("finish", &state), 1010)
	followup := healthTestClaim()
	followup.Mode = "followup"
	require.Equal(t, "skipped", healthTestApply(t, &state, followup, 1609)["status"])
	require.Equal(t, "claimed", healthTestApply(t, &state, followup, 1610)["status"])
	healthTestApply(t, &state, healthTestOwned("finish", &state), 1611)
	closed := healthTestIngest()
	closed.Event.State, closed.Event.Revision = "CLOSED", "2026-12-08T16:53:24.554613Z"
	healthTestApply(t, &state, closed, 1700)
	healthTestApply(t, &state, healthTestClaim(), 1701)
	healthTestApply(t, &state, healthTestOwned("finish", &state), 1702)
	require.False(t, state.Done)
	require.Equal(t, "claimed", healthTestApply(t, &state, followup, 2302)["status"])
	require.True(t, state.ClaimFinal)
	finished := healthTestApply(t, &state, healthTestOwned("finish", &state), 2303)
	require.True(t, finished["done"].(bool))
	require.Equal(t, "skipped", healthTestApply(t, &state, followup, 3000)["status"])
}

func TestServiceHealthDeliveryClaimAndThread(t *testing.T) {
	var state healthState
	healthTestApply(t, &state, healthTestIngest(), 1000)
	healthTestApply(t, &state, healthTestClaim(), 1000)
	prepare := healthTestOwned("prepare", &state)
	first := healthTestApply(t, &state, prepare, 1001)
	require.Equal(t, "send", first["status"])
	require.Empty(t, first["thread_ts"])
	_, _, err := healthTransition(&state, prepare, 1002)
	require.ErrorContains(t, err, "uncertain")
	ack := healthTestOwned("delivered", &state)
	ack.SlackTS = "1234567890.123456"
	healthTestApply(t, &state, ack, 1003)
	require.Equal(t, "duplicate", healthTestApply(t, &state, prepare, 1004)["status"])
	prepare.Fingerprint = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	second := healthTestApply(t, &state, prepare, 1005)
	require.Equal(t, ack.SlackTS, second["thread_ts"])
	ack.Fingerprint, ack.SlackTS = prepare.Fingerprint, "1234567890.222222"
	healthTestApply(t, &state, ack, 1006)
	require.Equal(t, "1234567890.123456", state.ThreadTS)
}

func TestServiceHealthUncertainDeliveryIsNotAutomaticallyRepeated(t *testing.T) {
	var state healthState
	healthTestApply(t, &state, healthTestIngest(), 1000)
	healthTestApply(t, &state, healthTestClaim(), 1000)
	healthTestApply(t, &state, healthTestOwned("prepare", &state), 1001)
	healthTestApply(t, &state, healthTestOwned("release", &state), 1002)
	blocked := healthTestApply(t, &state, healthTestClaim(), 1003)
	require.Equal(t, "blocked", blocked["status"])
	require.Equal(t, int64(1603), state.NextDue)
	require.NotEmpty(t, state.Pending)
}

func TestServiceHealthExpiredLeaseAndMonitoringDeadline(t *testing.T) {
	var state healthState
	healthTestApply(t, &state, healthTestIngest(), 1000)
	healthTestApply(t, &state, healthTestClaim(), 1000)
	_, _, err := healthTransition(&state, healthTestOwned("prepare", &state), 2200)
	require.ErrorContains(t, err, "expired")
	result := healthTestApply(t, &state, healthTestClaim(), 1000+6*3600)
	require.True(t, result["done"].(bool))
}

type healthMemoryClient struct {
	mu   sync.Mutex
	data map[string]string
	due  map[string]int64
}

func (m *healthMemoryClient) Get(ctx context.Context, key string) *redis.StringCmd {
	m.mu.Lock()
	defer m.mu.Unlock()
	if value, ok := m.data[key]; ok {
		return redis.NewStringResult(value, nil)
	}
	return redis.NewStringResult("", redis.Nil)
}

func (m *healthMemoryClient) Eval(ctx context.Context, script string, keys []string, args ...interface{}) *redis.Cmd {
	m.mu.Lock()
	defer m.mu.Unlock()
	if script == serviceHealthDue {
		incidents := []string{}
		for key, score := range m.due {
			if score <= args[0].(int64) {
				var state healthState
				if err := json.Unmarshal([]byte(m.data[key]), &state); err != nil {
					return redis.NewCmdResult(nil, err)
				}
				incidents = append(incidents, state.Event.Key)
			}
		}
		encoded, err := json.Marshal(incidents)
		return redis.NewCmdResult(string(encoded), err)
	}
	if script != serviceHealthCAS {
		return redis.NewCmdResult(nil, fmt.Errorf("unexpected script"))
	}
	if m.data[keys[0]] != args[0].(string) {
		return redis.NewCmdResult(int64(0), nil)
	}
	m.data[keys[0]] = args[1].(string)
	if m.due == nil {
		m.due = map[string]int64{}
	}
	if args[2].(int64) < 0 {
		delete(m.due, keys[0])
	} else {
		m.due[keys[0]] = args[2].(int64)
	}
	return redis.NewCmdResult(int64(1), nil)
}

func TestServiceHealthConcurrentIngestionAndClaims(t *testing.T) {
	client := &healthMemoryClient{data: map[string]string{}}
	var accepted, claims atomic.Int32
	run := func(request func(int) healthRequest, count func(map[string]interface{})) {
		var workers sync.WaitGroup
		for i := 0; i < 16; i++ {
			workers.Add(1)
			go func(i int) {
				defer workers.Done()
				result, err := updateHealthState(context.Background(), client, request(i))
				if err != nil {
					t.Error(err)
					return
				}
				count(result)
			}(i)
		}
		workers.Wait()
	}
	run(func(i int) healthRequest {
		r := healthTestIngest()
		r.Event.Revision = time.Now().UTC().Truncate(time.Minute).Format(time.RFC3339Nano)
		return r
	}, func(result map[string]interface{}) {
		if result["status"] == "accepted" {
			accepted.Add(1)
		}
	})
	require.Equal(t, int32(1), accepted.Load())
	run(func(i int) healthRequest {
		r := healthTestClaim()
		r.Owner = fmt.Sprintf("%032d", i)
		return r
	}, func(result map[string]interface{}) {
		if result["status"] == "claimed" {
			claims.Add(1)
		}
	})
	require.Equal(t, int32(1), claims.Load())
}

func TestServiceHealthActiveUpdateDoesNotRestartMonitoringLimit(t *testing.T) {
	var state healthState
	healthTestApply(t, &state, healthTestIngest(), 1000)
	deadline := state.Deadline
	healthTestApply(t, &state, healthTestClaim(), deadline)
	require.True(t, state.Done)
	update := healthTestIngest()
	update.Event.Revision = "2026-12-08T23:00:00Z"
	healthTestApply(t, &state, update, deadline+1)
	require.Equal(t, deadline, state.Deadline)
	require.True(t, state.Done)
	require.Equal(t, int64(-1), healthDueAt(state))
	closed := update
	closed.Event.State, closed.Event.Revision = "CLOSED", "2026-12-08T23:01:00Z"
	healthTestApply(t, &state, closed, deadline+60)
	require.False(t, state.Done)
	reopened := closed
	reopened.Event.State, reopened.Event.Revision = "ACTIVE", "2026-12-08T23:02:00Z"
	healthTestApply(t, &state, reopened, deadline+120)
	require.Equal(t, deadline+120+6*3600, state.Deadline)
}

func TestServiceHealthClosureNearLimitRetainsFinalCheck(t *testing.T) {
	var state healthState
	healthTestApply(t, &state, healthTestIngest(), 1000)
	closedAt := state.Deadline - 60
	closed := healthTestIngest()
	closed.Event.State, closed.Event.Revision = "CLOSED", "2026-12-08T22:38:00Z"
	healthTestApply(t, &state, closed, closedAt)
	healthTestApply(t, &state, healthTestClaim(), closedAt)
	healthTestApply(t, &state, healthTestOwned("finish", &state), closedAt+1)
	followup := healthTestClaim()
	followup.Mode = "followup"
	require.Equal(t, "claimed", healthTestApply(t, &state, followup, closedAt+601)["status"])
	require.True(t, state.ClaimFinal)
	healthTestApply(t, &state, healthTestOwned("finish", &state), closedAt+602)
	require.True(t, state.Done)
}

func TestServiceHealthDueQueueSurvivesLostIngestReply(t *testing.T) {
	client := &healthMemoryClient{data: map[string]string{}}
	ctx := context.Background()
	_, err := updateHealthState(ctx, client, healthTestIngest())
	require.NoError(t, err)
	replay, err := updateHealthState(ctx, client, healthTestIngest())
	require.NoError(t, err)
	require.Equal(t, "skipped", replay["status"])
	raw, err := client.Eval(ctx, serviceHealthDue, []string{serviceHealthDueIndex}, time.Now().Unix()).Text()
	require.NoError(t, err)
	var incidents []string
	require.NoError(t, json.Unmarshal([]byte(raw), &incidents))
	require.Equal(t, []string{healthTestKey}, incidents)
	claim := healthTestClaim()
	claim.Mode = "followup"
	result, err := updateHealthState(ctx, client, claim)
	require.NoError(t, err)
	require.Equal(t, "claimed", result["status"])
	raw, err = client.Eval(ctx, serviceHealthDue, []string{serviceHealthDueIndex}, time.Now().Unix()).Text()
	require.NoError(t, err)
	require.Equal(t, "[]", raw)
}

func TestServiceHealthFailedCycleWaitsTenMinutesAfterThreeAttempts(t *testing.T) {
	var state healthState
	healthTestApply(t, &state, healthTestIngest(), 1000)
	for attempt := int64(0); attempt < 3; attempt++ {
		claim := healthTestClaim()
		claim.Mode = "followup"
		require.Equal(t, "claimed", healthTestApply(t, &state, claim, 1000+attempt*2)["status"])
		healthTestApply(t, &state, healthTestOwned("release", &state), 1001+attempt*2)
		require.Greater(t, healthDueAt(state), 1001+attempt*2)
		other := claim
		other.Cycle = "33333333-3333-3333-3333-333333333333"
		require.Equal(t, "busy", healthTestApply(t, &state, other, 1001+attempt*2)["status"])
	}
	result := healthTestApply(t, &state, healthTestOwned("cooldown", &state), 1006)
	require.Equal(t, "cooldown", result["status"])
	require.Equal(t, int64(1606), healthDueAt(state))
	followup := healthTestClaim()
	followup.Mode = "followup"
	require.Equal(t, "skipped", healthTestApply(t, &state, followup, 1060)["status"])
	require.Equal(t, "skipped", healthTestApply(t, &state, followup, 1605)["status"])
	require.Equal(t, "claimed", healthTestApply(t, &state, followup, 1606)["status"])
}

func TestServiceHealthStaleCooldownCannotDelayNewRevisionOrCycle(t *testing.T) {
	var state healthState
	healthTestApply(t, &state, healthTestIngest(), 1000)
	healthTestApply(t, &state, healthTestClaim(), 1000)
	cooldown := healthTestOwned("cooldown", &state)
	healthTestApply(t, &state, healthTestOwned("release", &state), 1001)
	update := healthTestIngest()
	update.Event.Revision = "2026-12-08T16:40:00Z"
	healthTestApply(t, &state, update, 1002)
	require.Equal(t, "stale", healthTestApply(t, &state, cooldown, 1003)["status"])
	require.Equal(t, int64(1003), healthDueAt(state))
	newCycle := healthTestClaim()
	newCycle.Cycle = "33333333-3333-3333-3333-333333333333"
	healthTestApply(t, &state, newCycle, 1004)
	before := state
	require.Equal(t, "stale", healthTestApply(t, &state, cooldown, 1005)["status"])
	require.Equal(t, before, state)
}

func TestServiceHealthRealRedisDueBatch(t *testing.T) {
	address := os.Getenv("SERVICE_HEALTH_TEST_REDIS")
	if address == "" {
		t.Skip("set SERVICE_HEALTH_TEST_REDIS to an isolated local Redis instance")
	}
	host, _, err := net.SplitHostPort(address)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", host)
	client := redis.NewClient(&redis.Options{Addr: address})
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	count, err := client.DBSize(ctx).Result()
	require.NoError(t, err)
	require.Zero(t, count, "integration test requires an empty isolated instance")
	options := redisclient.Options{Client: client}
	prefix := fmt.Sprintf("example-project/test-%d-", time.Now().UnixNano())
	for i := 0; i < 4; i++ {
		request := healthTestIngest()
		request.Key = fmt.Sprintf("%s%d", prefix, i)
		request.Event.Key = request.Key
		_, err := updateHealthState(ctx, options, request)
		require.NoError(t, err)
	}
	due := func() []string {
		raw, err := client.Eval(ctx, serviceHealthDue, []string{serviceHealthDueIndex}, time.Now().Unix()).Text()
		require.NoError(t, err)
		var incidents []string
		require.NoError(t, json.Unmarshal([]byte(raw), &incidents))
		return incidents
	}
	seen := map[string]bool{}
	for _, expected := range []int{3, 1} {
		batch := due()
		require.Len(t, batch, expected)
		for _, key := range batch {
			require.False(t, seen[key])
			seen[key] = true
			claim := healthTestClaim()
			claim.Key, claim.Mode = key, "followup"
			result, err := updateHealthState(ctx, options, claim)
			require.NoError(t, err)
			require.Equal(t, "claimed", result["status"])
		}
	}
	require.Len(t, seen, 4)
	require.Empty(t, due())
}
