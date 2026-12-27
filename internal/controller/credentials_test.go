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
package controller

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"

	pgtenantv1alpha1 "github.com/franciscothierree/pgtenant-operator/api/v1alpha1"
)

func TestOtherLoginRole(t *testing.T) {
	for current, want := range map[string]string{"app_a": "app_b", "app_b": "app_a", "": "app_a", "garbage": "app_a"} {
		if got := otherLoginRole("app", current); got != want {
			t.Errorf("otherLoginRole(app, %q) = %q, want %q", current, got, want)
		}
	}
}

func TestCredentialFromSecret(t *testing.T) {
	rotatedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	valid := func() *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
				annotationRotatedAt:       rotatedAt.Format(time.RFC3339),
				annotationRotateRequest:   "req-1",
				annotationPreviousRetired: "true",
			}},
			Data: map[string][]byte{SecretKeyUsername: []byte("app_b"), SecretKeyPassword: []byte("s3cret")},
		}
	}

	cred, ok := credentialFromSecret(valid(), "app")
	want := credential{username: "app_b", password: "s3cret", rotatedAt: rotatedAt, rotateRequest: "req-1", previousRetired: true}
	if !ok || cred != want {
		t.Fatalf("got %+v, %v; want %+v, true", cred, ok, want)
	}

	unusable := map[string]func(*corev1.Secret){
		"foreign username":      func(s *corev1.Secret) { s.Data[SecretKeyUsername] = []byte("postgres") },
		"empty password":        func(s *corev1.Secret) { s.Data[SecretKeyPassword] = nil },
		"no rotation date":      func(s *corev1.Secret) { delete(s.Annotations, annotationRotatedAt) },
		"garbage rotation date": func(s *corev1.Secret) { s.Annotations[annotationRotatedAt] = "yesterday" },
	}
	for name, mutate := range unusable {
		t.Run(name, func(t *testing.T) {
			secret := valid()
			mutate(secret)
			if _, ok := credentialFromSecret(secret, "app"); ok {
				t.Error("a Secret that cannot be trusted must be treated as absent")
			}
		})
	}
	if _, ok := credentialFromSecret(nil, "app"); ok {
		t.Error("nil Secret must be treated as absent")
	}
}

func TestRotationTrigger(t *testing.T) {
	issued := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	hourly := &pgtenantv1alpha1.Rotation{Interval: metav1.Duration{Duration: time.Hour}}

	tests := []struct {
		name       string
		rotation   *pgtenantv1alpha1.Rotation
		annotation string
		handled    string
		now        time.Time
		want       string
	}{
		{name: "no schedule, no request", now: issued.Add(1000 * time.Hour)},
		{name: "before the interval", rotation: hourly, now: issued.Add(59 * time.Minute)},
		{name: "exactly at the interval", rotation: hourly, now: issued.Add(time.Hour), want: triggerScheduled},
		{name: "long overdue", rotation: hourly, now: issued.Add(48 * time.Hour), want: triggerScheduled},
		{name: "new request", annotation: "2", handled: "1", now: issued, want: triggerForced},
		{name: "request already honoured", annotation: "1", handled: "1", now: issued},
		{name: "annotation removed", annotation: "", handled: "1", now: issued},
		{name: "request wins over schedule", rotation: hourly, annotation: "2", handled: "1",
			now: issued.Add(2 * time.Hour), want: triggerForced},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			role := &pgtenantv1alpha1.DatabaseRole{Spec: pgtenantv1alpha1.DatabaseRoleSpec{Rotation: tt.rotation}}
			if tt.annotation != "" {
				role.Annotations = map[string]string{pgtenantv1alpha1.AnnotationRotate: tt.annotation}
			}
			cred := credential{rotatedAt: issued, rotateRequest: tt.handled}
			if got := rotationTrigger(role, cred, tt.now); got != tt.want {
				t.Errorf("rotationTrigger() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGracePeriod(t *testing.T) {
	role := &pgtenantv1alpha1.DatabaseRole{}
	if got := gracePeriod(role); got != defaultGracePeriod {
		t.Errorf("without a schedule: %s, want %s", got, defaultGracePeriod)
	}
	role.Spec.Rotation = &pgtenantv1alpha1.Rotation{GracePeriod: &metav1.Duration{Duration: time.Minute}}
	if got := gracePeriod(role); got != time.Minute {
		t.Errorf("with a schedule: %s, want 1m", got)
	}
}

// A rotation asked for during a grace period is announced once: the Secret
// carries the announced request from one pass to the next.
func TestDueRotationAnnouncesADeferralOnce(t *testing.T) {
	issued := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	recorder := events.NewFakeRecorder(10)
	r := &DatabaseRoleReconciler{base: base{Recorder: recorder}}
	role := &pgtenantv1alpha1.DatabaseRole{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{pgtenantv1alpha1.AnnotationRotate: "2"}},
		Spec:       pgtenantv1alpha1.DatabaseRoleSpec{RoleName: "app"},
	}
	server := &pgtenantv1alpha1.PostgresServer{}
	secret := &corev1.Secret{}
	applyCredential(secret, credential{username: "app_b", password: "s3cret", rotatedAt: issued, rotateRequest: "1"}, server, "db")

	// pass reads the Secret, decides, and writes the Secret back, as
	// syncCredential does when it does not rotate.
	pass := func(now time.Time) string {
		t.Helper()
		cred, ok := credentialFromSecret(secret, "app")
		if !ok {
			t.Fatal("the Secret must hold a usable credential")
		}
		trigger := r.dueRotation(role, &cred, now)
		applyCredential(secret, cred, server, "db")
		return trigger
	}

	during := issued.Add(time.Minute)
	for range 3 {
		if trigger := pass(during); trigger != "" {
			t.Fatalf("within the grace period: trigger %q, want none", trigger)
		}
	}
	if got := len(recorder.Events); got != 1 {
		t.Errorf("%d RotationDeferred events for one request over three passes, want 1", got)
	}
	if got := secret.Annotations[annotationRotateDeferred]; got != "forced:2" {
		t.Errorf("announced request in the Secret: %q, want %q", got, "forced:2")
	}

	role.Annotations[pgtenantv1alpha1.AnnotationRotate] = "3"
	pass(during)
	if got := len(recorder.Events); got != 2 {
		t.Errorf("%d events after a different request, want 2", got)
	}

	if trigger := pass(issued.Add(defaultGracePeriod)); trigger != triggerForced {
		t.Errorf("after the grace period: trigger %q, want %q", trigger, triggerForced)
	}
	if _, kept := secret.Annotations[annotationRotateDeferred]; kept {
		t.Error("the announced request must be forgotten once nothing is postponed")
	}
	if got := len(recorder.Events); got != 2 {
		t.Errorf("%d events after the grace period, want 2", got)
	}
}
