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
package v1alpha1

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	pgtenantv1alpha1 "github.com/franciscothierree/pgtenant-operator/api/v1alpha1"
)

// The webhooks are exercised through a real API server: the request goes
// through the ValidatingWebhookConfiguration generated in config/webhook.
var _ = Describe("Immutable fields", func() {
	var namespace string

	BeforeEach(func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "webhook-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		namespace = ns.Name
	})

	expectImmutable := func(obj client.Object, fieldPath string) {
		GinkgoHelper()
		err := k8sClient.Update(ctx, obj)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected an Invalid error, got: %v", err)
		Expect(err.Error()).To(ContainSubstring(fieldPath))
		Expect(err.Error()).To(ContainSubstring("field is immutable"))
	}

	Context("Database", func() {
		var db *pgtenantv1alpha1.Database

		BeforeEach(func() {
			db = &pgtenantv1alpha1.Database{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "db"},
				Spec: pgtenantv1alpha1.DatabaseSpec{
					ServerRef: pgtenantv1alpha1.LocalReference{Name: "pg"},
					Name:      "orders",
				},
			}
			Expect(k8sClient.Create(ctx, db)).To(Succeed())
		})

		It("rejects a change of spec.name", func() {
			db.Spec.Name = "billing"
			expectImmutable(db, "spec.name")
		})

		It("rejects a change of spec.serverRef", func() {
			db.Spec.ServerRef.Name = "other"
			expectImmutable(db, "spec.serverRef.name")
		})

		It("accepts a change of deletionPolicy", func() {
			db.Spec.DeletionPolicy = pgtenantv1alpha1.DeletionPolicyDrop
			Expect(k8sClient.Update(ctx, db)).To(Succeed())
		})
	})

	Context("DatabaseRole", func() {
		var role *pgtenantv1alpha1.DatabaseRole

		BeforeEach(func() {
			role = &pgtenantv1alpha1.DatabaseRole{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "app"},
				Spec: pgtenantv1alpha1.DatabaseRoleSpec{
					ServerRef:   pgtenantv1alpha1.LocalReference{Name: "pg"},
					DatabaseRef: pgtenantv1alpha1.LocalReference{Name: "db"},
					RoleName:    "app",
				},
			}
			Expect(k8sClient.Create(ctx, role)).To(Succeed())
		})

		It("rejects a change of spec.roleName", func() {
			role.Spec.RoleName = "other"
			expectImmutable(role, "spec.roleName")
		})

		It("rejects a change of spec.databaseRef", func() {
			role.Spec.DatabaseRef.Name = "other"
			expectImmutable(role, "spec.databaseRef.name")
		})

		It("rejects a change of spec.serverRef", func() {
			role.Spec.ServerRef.Name = "other"
			expectImmutable(role, "spec.serverRef.name")
		})

		It("rejects a change of the Secret name, explicit or defaulted", func() {
			role.Spec.SecretName = "elsewhere"
			expectImmutable(role, "spec.secretName")
		})

		It("accepts spelling out the default Secret name", func() {
			role.Spec.SecretName = role.Name
			Expect(k8sClient.Update(ctx, role)).To(Succeed())
		})

		It("accepts a change of grants, rotation and deletionPolicy", func() {
			role.Spec.Grants.Database = []pgtenantv1alpha1.DatabasePrivilege{"CREATE"}
			role.Spec.Rotation = &pgtenantv1alpha1.Rotation{Interval: metav1.Duration{Duration: 24 * 3600e9}}
			role.Spec.DeletionPolicy = pgtenantv1alpha1.DeletionPolicyDrop
			Expect(k8sClient.Update(ctx, role)).To(Succeed())
		})
	})
})
