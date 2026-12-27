/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
// Package metrics declares the operator's own Prometheus metrics. They are
// served next to the controller-runtime metrics (reconcile rate, errors,
// workqueue depth) on the manager's metrics endpoint.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	// DriftRepairs counts the times the operator found PostgreSQL out of line
	// with a spec it had already synced, and put it back.
	DriftRepairs = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "pgtenant_drift_repairs_total",
		Help: "Manual changes detected in PostgreSQL and repaired, by resource kind and drift type.",
	}, []string{"kind", "type"})

	// Rotations counts credential rotations.
	Rotations = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "pgtenant_credential_rotations_total",
		Help: "Credential rotations performed, by trigger (scheduled or forced).",
	}, []string{"trigger"})

	// ConnectFailures counts failed attempts to reach a PostgreSQL server.
	ConnectFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "pgtenant_postgres_connect_failures_total",
		Help: "Connection attempts to PostgreSQL that failed because the server was unreachable, by controller.",
	}, []string{"controller"})
)

func init() {
	ctrlmetrics.Registry.MustRegister(DriftRepairs, Rotations, ConnectFailures)
}
