/*
 * Copyright 2026 InfAI (CC SES)
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *    http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package test

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SENERGY-Platform/connection-log-worker/lib/config"
	"github.com/SENERGY-Platform/connection-log-worker/lib/controller"
	"github.com/SENERGY-Platform/connection-log-worker/lib/model"
	"github.com/SENERGY-Platform/connection-log-worker/test/server"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	hubHealthStateMetric      = "connectionlog_worker_hub_health_state"
	hubHealthStaleStateMetric = "connectionlog_worker_hub_health_stale_state"
	hubHealthReportsMetric    = "connectionlog_worker_hub_health_reports"
	hubCloudLostMetric        = "connectionlog_worker_hub_cloud_connection_lost"
)

func TestHubHealthMetrics(t *testing.T) {
	wg := &sync.WaitGroup{}
	defer wg.Wait()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	conf, err := config.Load("../config.json")
	if err != nil {
		t.Fatal(err)
	}
	conf.HubOfflineNotificationDelay = "-"
	conf.HubUnhealthyNotificationDelay = "-"
	conf.HubHealthStaleAge = "15m"
	conf.HubHealthTopic = "gateway_health" // no consumer is started here, the controller only needs to know it is enabled
	mongoPort, _, err := server.MongoDB(ctx, wg)
	if err != nil {
		t.Fatal(err)
	}
	conf.MongoUrl = "mongodb://localhost:" + mongoPort
	// the controller creates the history tables on start
	if err = server.StartTimescale(ctx, wg, &conf); err != nil {
		t.Fatal(err)
	}

	// the controller creates the unique index on hub_id
	control, err := controller.New(ctx, conf)
	if err != nil {
		t.Fatal(err)
	}
	collector := control.HubHealthCollector()

	mongoClient, err := mongo.Connect(ctx, options.Client().ApplyURI(conf.MongoUrl))
	if err != nil {
		t.Fatal(err)
	}
	defer mongoClient.Disconnect(context.Background())
	healths := mongoClient.Database(conf.MongoDatabase).Collection(conf.HubHealthCollection)
	inactive := mongoClient.Database(conf.MongoDatabase).Collection(conf.HubInactiveCollection)
	ignoring := mongoClient.Database(conf.MongoDatabase).Collection(conf.HubIgnoreModuleUpdatesCollection)
	moduleUpdates := mongoClient.Database(conf.MongoDatabase).Collection(conf.HubModuleUpdateInfoCollection)
	hubStates := mongoClient.Database(conf.MongoDatabase).Collection(conf.HubStateCollection)

	reset := func(t *testing.T, docs ...bson.M) {
		t.Helper()
		if _, err := healths.DeleteMany(ctx, bson.M{}); err != nil {
			t.Fatal(err)
		}
		for _, c := range []*mongo.Collection{inactive, ignoring, moduleUpdates, hubStates} {
			if _, err := c.DeleteMany(ctx, bson.M{}); err != nil {
				t.Fatal(err)
			}
		}
		for _, doc := range docs {
			if _, err := healths.InsertOne(ctx, doc); err != nil {
				t.Fatal(err)
			}
		}
	}
	report := func(hub string, state any, age time.Duration) bson.M {
		return bson.M{
			"hub_id":   hub,
			"state":    state,
			"reasons":  []string{"must not leak into metrics"},
			"report":   bson.M{"state": state},
			"received": time.Now().Add(-age),
		}
	}

	t.Run("fresh reports are exported per hub, stale ones as stale state and counted", func(t *testing.T) {
		reset(t,
			report("hub-undetermined", 0, time.Minute),
			report("hub-healthy", 1, time.Minute),
			report("hub-unhealthy", 2, time.Minute),
			report("hub-stale", 2, 20*time.Minute),
		)
		expected := `
# HELP connectionlog_worker_hub_health_state state of the latest health report per hub (0 undetermined, 1 healthy, 2 unhealthy); only reports that are not stale
# TYPE connectionlog_worker_hub_health_state gauge
connectionlog_worker_hub_health_state{hub_id="hub-healthy"} 1
connectionlog_worker_hub_health_state{hub_id="hub-undetermined"} 0
connectionlog_worker_hub_health_state{hub_id="hub-unhealthy"} 2
# HELP connectionlog_worker_hub_health_stale_state state of the latest health report per hub (0 undetermined, 1 healthy, 2 unhealthy); only reports that are stale, not of inactive hubs
# TYPE connectionlog_worker_hub_health_stale_state gauge
connectionlog_worker_hub_health_stale_state{hub_id="hub-stale"} 2
# HELP connectionlog_worker_hub_health_reports number of stored hub health reports by state (0, 1, 2), "stale" and "inactive"; the last two are not counted in 0, 1, 2
# TYPE connectionlog_worker_hub_health_reports gauge
connectionlog_worker_hub_health_reports{state="0"} 1
connectionlog_worker_hub_health_reports{state="1"} 1
connectionlog_worker_hub_health_reports{state="2"} 1
connectionlog_worker_hub_health_reports{state="stale"} 1
connectionlog_worker_hub_health_reports{state="inactive"} 0
`
		// the new gauges have no series without data, so they must not appear next to the expected ones
		if err := testutil.CollectAndCompare(collector, strings.NewReader(expected), hubHealthStateMetric, hubHealthStaleStateMetric, hubHealthReportsMetric, hubModulesOutdatedMetric, hubHealthMissingMetric); err != nil {
			t.Error(err)
		}
	})

	t.Run("module and missing report gauges", func(t *testing.T) {
		reset(t, report("hub-reporting", 1, time.Minute))
		pending := func(hub string, module string, age time.Duration) any {
			return bson.M{"hub_id": hub, "module_id": module, "name": module, "version": "v1", "next_version": "v2", "pending_since": time.Now().Add(-age).Unix(), "notified": false}
		}
		if _, err := moduleUpdates.InsertMany(ctx, []any{
			pending("hub-old", "a", 200*time.Hour),
			pending("hub-old", "b", 169*time.Hour),
			pending("hub-old", "c", time.Hour),
			pending("hub-young", "a", time.Hour),
			pending("hub-inactive", "a", 200*time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := inactive.InsertMany(ctx, []any{bson.M{"hub_id": "hub-inactive"}, bson.M{"hub_id": "hub-inactive-silent"}}); err != nil {
			t.Fatal(err)
		}
		since := func(ago time.Duration) int64 { return time.Now().Add(-ago).Unix() }
		if _, err := hubStates.InsertMany(ctx, []any{
			bson.M{"gateway": "hub-silent", "online": true, "since": since(time.Hour)},
			bson.M{"gateway": "hub-reporting", "online": true, "since": since(time.Hour)},
			bson.M{"gateway": "hub-new", "online": true, "since": since(time.Minute)},
			bson.M{"gateway": "hub-offline", "online": false, "since": since(time.Hour)},
			bson.M{"gateway": "hub-inactive-silent", "online": true, "since": since(time.Hour)},
		}); err != nil {
			t.Fatal(err)
		}
		expected := `
# HELP connectionlog_worker_hub_modules_outdated number of modules per hub whose update has been pending for longer than HubModuleOutdatedAge; only hubs with at least one, not of inactive hubs
# TYPE connectionlog_worker_hub_modules_outdated gauge
connectionlog_worker_hub_modules_outdated{hub_id="hub-old"} 2
# HELP connectionlog_worker_hub_health_missing 1 for hubs that have been online for longer than HubHealthStaleAge and have no stored health report; not of inactive hubs, only exported if the health consumer is enabled
# TYPE connectionlog_worker_hub_health_missing gauge
connectionlog_worker_hub_health_missing{hub_id="hub-silent"} 1
`
		if err := testutil.CollectAndCompare(collector, strings.NewReader(expected), hubModulesOutdatedMetric, hubHealthMissingMetric); err != nil {
			t.Error(err)
		}
	})

	t.Run("a hub ignoring module updates only loses the outdated modules series", func(t *testing.T) {
		reset(t, report("hub-ignoring", 2, time.Minute), report("hub-other", 2, time.Minute))
		pending := func(hub string) any {
			return bson.M{"hub_id": hub, "module_id": "a", "name": "a", "version": "v1", "next_version": "v2", "pending_since": time.Now().Add(-200 * time.Hour).Unix(), "notified": false}
		}
		if _, err := moduleUpdates.InsertMany(ctx, []any{pending("hub-ignoring"), pending("hub-other")}); err != nil {
			t.Fatal(err)
		}
		if _, err := ignoring.InsertOne(ctx, bson.M{"hub_id": "hub-ignoring"}); err != nil {
			t.Fatal(err)
		}
		expected := `
# HELP connectionlog_worker_hub_modules_outdated number of modules per hub whose update has been pending for longer than HubModuleOutdatedAge; only hubs with at least one, not of inactive hubs
# TYPE connectionlog_worker_hub_modules_outdated gauge
connectionlog_worker_hub_modules_outdated{hub_id="hub-other"} 1
`
		if err := testutil.CollectAndCompare(collector, strings.NewReader(expected), hubModulesOutdatedMetric); err != nil {
			t.Error(err)
		}
		if n := testutil.CollectAndCount(collector, hubHealthStateMetric); n != 2 {
			t.Errorf("expected the health series of both hubs, got %d", n)
		}
		if _, err := ignoring.DeleteMany(ctx, bson.M{}); err != nil {
			t.Fatal(err)
		}
		if n := testutil.CollectAndCount(collector, hubModulesOutdatedMetric); n != 2 {
			t.Errorf("expected the series back once the flag is removed, got %d", n)
		}
	})

	t.Run("cloud connection losses are exported for fresh, active hubs with a known value", func(t *testing.T) {
		withLost := func(hub string, lost any, age time.Duration) bson.M {
			doc := report(hub, 1, age)
			if lost != nil {
				doc["cloud_connection_lost"] = lost
			}
			return doc
		}
		reset(t,
			withLost("hub-flapping", 7, time.Minute),
			withLost("hub-stable", 0, time.Minute),
			withLost("hub-unknown", nil, time.Minute),
			withLost("hub-stale", 9, 20*time.Minute),
			withLost("hub-inactive", 9, time.Minute),
		)
		if _, err := inactive.InsertOne(ctx, bson.M{"hub_id": "hub-inactive"}); err != nil {
			t.Fatal(err)
		}
		expected := `
# HELP connectionlog_worker_hub_cloud_connection_lost how often the gateway lost its connection to the cloud broker in the last hour, as reported; only reports that are not stale and carry the value, not of inactive hubs
# TYPE connectionlog_worker_hub_cloud_connection_lost gauge
connectionlog_worker_hub_cloud_connection_lost{hub_id="hub-flapping"} 7
connectionlog_worker_hub_cloud_connection_lost{hub_id="hub-stable"} 0
`
		if err := testutil.CollectAndCompare(collector, strings.NewReader(expected), hubCloudLostMetric); err != nil {
			t.Error(err)
		}
	})

	t.Run("the stored report carries the cloud connection losses as its own field", func(t *testing.T) {
		reset(t)
		send := func(hub string, extra string) {
			t.Helper()
			raw := `{"hub_id":"` + hub + `","time":"` + time.Now().UTC().Format(time.RFC3339Nano) + `","report":{"state":1` + extra + `}}`
			msg, err := model.ParseHubHealthMessage([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			if err = control.LogHubHealth(msg); err != nil {
				t.Fatal(err)
			}
		}
		send("hub-reports", `,"cloud_connection":{"lost_last_hour":4}`)
		send("hub-old-gateway", ``)
		var doc bson.M
		if err := healths.FindOne(ctx, bson.M{"hub_id": "hub-reports"}).Decode(&doc); err != nil {
			t.Fatal(err)
		}
		if lost := doc["cloud_connection_lost"]; lost != int32(4) && lost != int64(4) {
			t.Errorf("unexpected stored value %#v", doc["cloud_connection_lost"])
		}
		doc = bson.M{}
		if err := healths.FindOne(ctx, bson.M{"hub_id": "hub-old-gateway"}).Decode(&doc); err != nil {
			t.Fatal(err)
		}
		if _, ok := doc["cloud_connection_lost"]; ok {
			t.Errorf("expected no field for a gateway that does not report it, got %#v", doc)
		}
		expected := `
# HELP connectionlog_worker_hub_cloud_connection_lost how often the gateway lost its connection to the cloud broker in the last hour, as reported; only reports that are not stale and carry the value, not of inactive hubs
# TYPE connectionlog_worker_hub_cloud_connection_lost gauge
connectionlog_worker_hub_cloud_connection_lost{hub_id="hub-reports"} 4
`
		if err := testutil.CollectAndCompare(collector, strings.NewReader(expected), hubCloudLostMetric); err != nil {
			t.Error(err)
		}
	})

	t.Run("empty collection still reports every state with 0", func(t *testing.T) {
		reset(t)
		expected := `
# HELP connectionlog_worker_hub_health_reports number of stored hub health reports by state (0, 1, 2), "stale" and "inactive"; the last two are not counted in 0, 1, 2
# TYPE connectionlog_worker_hub_health_reports gauge
connectionlog_worker_hub_health_reports{state="0"} 0
connectionlog_worker_hub_health_reports{state="1"} 0
connectionlog_worker_hub_health_reports{state="2"} 0
connectionlog_worker_hub_health_reports{state="stale"} 0
connectionlog_worker_hub_health_reports{state="inactive"} 0
`
		if err := testutil.CollectAndCompare(collector, strings.NewReader(expected), hubHealthStateMetric, hubHealthStaleStateMetric, hubHealthReportsMetric); err != nil {
			t.Error(err)
		}
	})

	t.Run("inactive hubs have no series and are counted as inactive", func(t *testing.T) {
		reset(t,
			report("hub-active-fresh", 2, time.Minute),
			report("hub-active-stale", 2, 20*time.Minute),
			report("hub-inactive-fresh", 2, time.Minute),
			report("hub-inactive-stale", 2, 20*time.Minute),
			report("hub-inactive-healthy", 1, time.Minute),
		)
		if _, err := inactive.InsertMany(ctx, []any{
			bson.M{"hub_id": "hub-inactive-fresh"},
			bson.M{"hub_id": "hub-inactive-stale"},
			bson.M{"hub_id": "hub-inactive-healthy"},
			bson.M{"hub_id": "hub-inactive-without-report"},
		}); err != nil {
			t.Fatal(err)
		}
		expected := `
# HELP connectionlog_worker_hub_health_state state of the latest health report per hub (0 undetermined, 1 healthy, 2 unhealthy); only reports that are not stale
# TYPE connectionlog_worker_hub_health_state gauge
connectionlog_worker_hub_health_state{hub_id="hub-active-fresh"} 2
# HELP connectionlog_worker_hub_health_stale_state state of the latest health report per hub (0 undetermined, 1 healthy, 2 unhealthy); only reports that are stale, not of inactive hubs
# TYPE connectionlog_worker_hub_health_stale_state gauge
connectionlog_worker_hub_health_stale_state{hub_id="hub-active-stale"} 2
# HELP connectionlog_worker_hub_health_reports number of stored hub health reports by state (0, 1, 2), "stale" and "inactive"; the last two are not counted in 0, 1, 2
# TYPE connectionlog_worker_hub_health_reports gauge
connectionlog_worker_hub_health_reports{state="0"} 0
connectionlog_worker_hub_health_reports{state="1"} 0
connectionlog_worker_hub_health_reports{state="2"} 1
connectionlog_worker_hub_health_reports{state="stale"} 1
connectionlog_worker_hub_health_reports{state="inactive"} 3
`
		if err := testutil.CollectAndCompare(collector, strings.NewReader(expected), hubHealthStateMetric, hubHealthStaleStateMetric, hubHealthReportsMetric); err != nil {
			t.Error(err)
		}
	})

	t.Run("a hub that becomes active again is exported again", func(t *testing.T) {
		reset(t, report("hub-flip", 2, time.Minute))
		if _, err := inactive.InsertOne(ctx, bson.M{"hub_id": "hub-flip"}); err != nil {
			t.Fatal(err)
		}
		if n := testutil.CollectAndCount(collector, hubHealthStateMetric); n != 0 {
			t.Fatalf("expected no series while inactive, got %d", n)
		}
		if _, err := inactive.DeleteMany(ctx, bson.M{"hub_id": "hub-flip"}); err != nil {
			t.Fatal(err)
		}
		if n := testutil.CollectAndCount(collector, hubHealthStateMetric); n != 1 {
			t.Errorf("expected 1 series, got %d", n)
		}
	})

	t.Run("stale state follows the stored state", func(t *testing.T) {
		reset(t,
			report("hub-stale-0", 0, 20*time.Minute),
			report("hub-stale-1", 1, 20*time.Minute),
			report("hub-stale-2", 2, 20*time.Minute),
		)
		expected := `
# HELP connectionlog_worker_hub_health_stale_state state of the latest health report per hub (0 undetermined, 1 healthy, 2 unhealthy); only reports that are stale, not of inactive hubs
# TYPE connectionlog_worker_hub_health_stale_state gauge
connectionlog_worker_hub_health_stale_state{hub_id="hub-stale-0"} 0
connectionlog_worker_hub_health_stale_state{hub_id="hub-stale-1"} 1
connectionlog_worker_hub_health_stale_state{hub_id="hub-stale-2"} 2
`
		if err := testutil.CollectAndCompare(collector, strings.NewReader(expected), hubHealthStateMetric, hubHealthStaleStateMetric); err != nil {
			t.Error(err)
		}
	})

	t.Run("deleted hub disappears on the next scrape", func(t *testing.T) {
		reset(t, report("hub-a", 2, time.Minute), report("hub-b", 1, time.Minute))
		if n := testutil.CollectAndCount(collector, hubHealthStateMetric); n != 2 {
			t.Fatalf("expected 2 series, got %d", n)
		}
		if _, err := healths.DeleteOne(ctx, bson.M{"hub_id": "hub-a"}); err != nil {
			t.Fatal(err)
		}
		if n := testutil.CollectAndCount(collector, hubHealthStateMetric); n != 1 {
			t.Errorf("expected 1 series, got %d", n)
		}
	})

	t.Run("missing report gauge is quiet without the health consumer", func(t *testing.T) {
		reset(t)
		if _, err := hubStates.InsertOne(ctx, bson.M{"gateway": "hub-silent", "online": true, "since": time.Now().Add(-time.Hour).Unix()}); err != nil {
			t.Fatal(err)
		}
		disabledConf := conf
		disabledConf.HubHealthTopic = "-"
		disabled, err := controller.New(ctx, disabledConf)
		if err != nil {
			t.Fatal(err)
		}
		if n := testutil.CollectAndCount(disabled.HubHealthCollector(), hubHealthMissingMetric); n != 0 {
			t.Errorf("expected no series, got %d", n)
		}
		if n := testutil.CollectAndCount(collector, hubHealthMissingMetric); n != 1 {
			t.Errorf("expected the series with the consumer enabled, got %d", n)
		}
	})

	t.Run("an unreadable module update fails the scrape", func(t *testing.T) {
		reset(t)
		if _, err := moduleUpdates.InsertOne(ctx, bson.M{"hub_id": 5, "module_id": "a", "pending_since": time.Now().Add(-200 * time.Hour).Unix()}); err != nil {
			t.Fatal(err)
		}
		err := testutil.CollectAndCompare(collector, strings.NewReader(""), hubModulesOutdatedMetric, hubHealthMissingMetric)
		if err == nil {
			t.Fatal("expected the scrape to fail")
		}
	})

	t.Run("an unreadable report fails the scrape", func(t *testing.T) {
		reset(t, report("hub-broken", "not a number", time.Minute))
		err := testutil.CollectAndCompare(collector, strings.NewReader(""), hubHealthStateMetric, hubHealthStaleStateMetric, hubHealthReportsMetric)
		if err == nil {
			t.Fatal("expected the scrape to fail")
		}
		if strings.Contains(err.Error(), "must not leak") || strings.Contains(err.Error(), "hub-broken") {
			t.Errorf("error leaks report content: %v", err)
		}
	})

	t.Run("an unreadable inactive flag fails the scrape", func(t *testing.T) {
		reset(t, report("hub-ok", 1, time.Minute))
		if _, err := inactive.InsertOne(ctx, bson.M{"hub_id": 5}); err != nil {
			t.Fatal(err)
		}
		// Gather fails only if the collector reports an error, unlike a mismatch in CollectAndCompare
		registry := prometheus.NewPedanticRegistry()
		registry.MustRegister(collector)
		if _, err := registry.Gather(); err == nil {
			t.Fatal("expected the scrape to fail")
		}
	})

	t.Run("served on /metrics", func(t *testing.T) {
		reset(t, report("hub-http", 2, time.Minute))
		srv := httptest.NewServer(control.MetricsHandler())
		defer srv.Close()
		expected := `
# HELP connectionlog_worker_hub_health_state state of the latest health report per hub (0 undetermined, 1 healthy, 2 unhealthy); only reports that are not stale
# TYPE connectionlog_worker_hub_health_state gauge
connectionlog_worker_hub_health_state{hub_id="hub-http"} 2
`
		if err := testutil.ScrapeAndCompare(srv.URL, strings.NewReader(expected), hubHealthStateMetric); err != nil {
			t.Error(err)
		}
	})
}
