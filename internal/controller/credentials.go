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
	"fmt"
	"net"
	"net/url"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"

	pgtenantv1alpha1 "github.com/franciscothierree/pgtenant-operator/api/v1alpha1"
)

// Keys of the credentials Secret.
const (
	SecretKeyUsername = "username"
	SecretKeyPassword = "password"
	SecretKeyHost     = "host"
	SecretKeyPort     = "port"
	SecretKeyDatabase = "database"
	SecretKeyURI      = "uri"
)

// Annotations of the credentials Secret. Together with the username and the
// password they are the rotation state: nothing is kept in memory, so a
// restarted operator resumes from what the Secret says. Status is read in one
// case only, when the Secret is lost while both login roles are open
// (rebuildLoginRole).
const (
	// annotationRotatedAt is when the active credential was issued.
	annotationRotatedAt = "pgtenant.dev/rotated-at"
	// annotationRotateRequest is the value of the pgtenant.dev/rotate
	// annotation that was last honoured.
	annotationRotateRequest = "pgtenant.dev/rotate-request"
	// annotationPreviousRetired is "true" once the login role that was active
	// before the last rotation has been disabled.
	annotationPreviousRetired = "pgtenant.dev/previous-retired"
	// annotationRotateDeferred names the rotation request whose postponement
	// has been announced with a RotationDeferred event, so that the event is
	// emitted once and not at every pass of the wait. Absent otherwise.
	annotationRotateDeferred = "pgtenant.dev/rotate-deferred"
)

// defaultGracePeriod applies to forced rotations of a role that has no
// rotation schedule. It equals the default the CRD sets on
// spec.rotation.gracePeriod.
const defaultGracePeriod = 5 * time.Minute

// The two login roles of a DatabaseRole. Exactly one is published in the
// Secret at any time; a rotation switches to the other one.
func loginRoles(roleName string) (slotA, slotB string) {
	return roleName + "_a", roleName + "_b"
}

func otherLoginRole(roleName, current string) string {
	slotA, slotB := loginRoles(roleName)
	if current == slotA {
		return slotB
	}
	return slotA
}

// credential is the rotation state read from the Secret.
type credential struct {
	username  string
	password  string
	rotatedAt time.Time
	// rotateRequest is the last honoured value of the rotate annotation.
	rotateRequest string
	// previousRetired is true once the other login role has been disabled.
	previousRetired bool
	// deferredRequest is the postponed rotation already announced, if any.
	deferredRequest string
}

// credentialFromSecret returns the state stored in the Secret, or false when
// the Secret is absent or does not hold a usable credential for this role
// (for example after someone emptied it).
func credentialFromSecret(secret *corev1.Secret, roleName string) (credential, bool) {
	if secret == nil {
		return credential{}, false
	}
	cred := credential{
		username:        string(secret.Data[SecretKeyUsername]),
		password:        string(secret.Data[SecretKeyPassword]),
		rotateRequest:   secret.Annotations[annotationRotateRequest],
		previousRetired: secret.Annotations[annotationPreviousRetired] == "true",
		deferredRequest: secret.Annotations[annotationRotateDeferred],
	}
	slotA, slotB := loginRoles(roleName)
	if (cred.username != slotA && cred.username != slotB) || cred.password == "" {
		return credential{}, false
	}
	rotatedAt, err := time.Parse(time.RFC3339, secret.Annotations[annotationRotatedAt])
	if err != nil {
		return credential{}, false
	}
	cred.rotatedAt = rotatedAt
	return cred, true
}

// applyCredential writes the credential and the connection details into the
// Secret.
func applyCredential(
	secret *corev1.Secret, cred credential, server *pgtenantv1alpha1.PostgresServer, database string,
) {
	port := strconv.Itoa(int(server.Spec.Port))
	uri := url.URL{
		Scheme:   "postgresql",
		User:     url.UserPassword(cred.username, cred.password),
		Host:     net.JoinHostPort(server.Spec.Host, port),
		Path:     "/" + database,
		RawQuery: url.Values{"sslmode": {server.Spec.SSLMode}}.Encode(),
	}
	secret.Type = corev1.SecretTypeOpaque
	secret.Data = map[string][]byte{
		SecretKeyUsername: []byte(cred.username),
		SecretKeyPassword: []byte(cred.password),
		SecretKeyHost:     []byte(server.Spec.Host),
		SecretKeyPort:     []byte(port),
		SecretKeyDatabase: []byte(database),
		SecretKeyURI:      []byte(uri.String()),
	}
	if secret.Annotations == nil {
		secret.Annotations = map[string]string{}
	}
	secret.Annotations[annotationRotatedAt] = cred.rotatedAt.UTC().Format(time.RFC3339)
	secret.Annotations[annotationRotateRequest] = cred.rotateRequest
	secret.Annotations[annotationPreviousRetired] = fmt.Sprintf("%t", cred.previousRetired)
	if cred.deferredRequest != "" {
		secret.Annotations[annotationRotateDeferred] = cred.deferredRequest
	} else {
		delete(secret.Annotations, annotationRotateDeferred)
	}
	if secret.Labels == nil {
		secret.Labels = map[string]string{}
	}
	secret.Labels["app.kubernetes.io/managed-by"] = "pgtenant-operator"
}

// rotationTrigger tells whether the credential must be rotated now and why.
func rotationTrigger(role *pgtenantv1alpha1.DatabaseRole, cred credential, now time.Time) string {
	if request := role.Annotations[pgtenantv1alpha1.AnnotationRotate]; request != "" && request != cred.rotateRequest {
		return triggerForced
	}
	if role.Spec.Rotation != nil && !now.Before(cred.rotatedAt.Add(role.Spec.Rotation.Interval.Duration)) {
		return triggerScheduled
	}
	return ""
}

func gracePeriod(role *pgtenantv1alpha1.DatabaseRole) time.Duration {
	if role.Spec.Rotation != nil && role.Spec.Rotation.GracePeriod != nil {
		return role.Spec.Rotation.GracePeriod.Duration
	}
	return defaultGracePeriod
}
