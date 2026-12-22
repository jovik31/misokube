// Package policyhealth reports successful policy publication independently
// of the kubelet heartbeat. The Lease is only a scheduling signal.
package policyhealth

import (
	"context"
	"fmt"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	coordinationclient "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/utils/ptr"
)

const (
	Duration = 30 * time.Second
	Label    = "misokube.com/policy-heartbeat"
)

// A worker reusing a Node name cannot inherit the old worker's heartbeat.
func Name(uid types.UID) string { return "misokube-policy-" + string(uid) }

type Publisher struct {
	leases coordinationclient.LeaseInterface
	owner  metav1.OwnerReference
	last   *coordinationv1.Lease
}

func NewPublisher(leases coordinationclient.LeaseInterface, node *corev1.Node) *Publisher {
	return &Publisher{leases: leases, owner: metav1.OwnerReference{
		APIVersion: "v1", Kind: "Node", Name: node.Name, UID: node.UID,
	}}
}

// Prepare checks write access before enabling traffic at startup and after
// a failed heartbeat. An undated Lease never makes a worker eligible. This
// prevents a persistent write failure reopening the rules on every retry.
func (p *Publisher) Prepare(ctx context.Context) error {
	if p.last != nil {
		return nil
	}
	return p.write(ctx, nil)
}

// Renew runs on the single policy writer. Date the heartbeat at the start
// of the read so delayed publication cannot extend the snapshot lifetime.
func (p *Publisher) Renew(ctx context.Context, began time.Time) error {
	return p.write(ctx, &metav1.MicroTime{Time: began})
}

// Withdraw immediately clears readiness when the API is reachable. If the
// write fails, the previous renewal still expires at its original deadline.
func (p *Publisher) Withdraw(ctx context.Context) error {
	return p.write(ctx, nil)
}

func (p *Publisher) write(ctx context.Context, renewed *metav1.MicroTime) error {
	name := Name(p.owner.UID)
	if p.last == nil {
		current, err := p.leases.Get(ctx, name, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if err == nil {
			p.last = current
		}
	}
	next := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Labels: map[string]string{Label: "true"},
			OwnerReferences: []metav1.OwnerReference{p.owner},
		},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity: ptr.To(string(p.owner.UID)), LeaseDurationSeconds: ptr.To(int32(Duration / time.Second)),
			RenewTime: renewed,
		},
	}
	var err error
	if p.last == nil {
		p.last, err = p.leases.Create(ctx, next, metav1.CreateOptions{})
	} else {
		if !ownedBy(p.last, p.owner.Name, p.owner.UID) {
			p.last = nil
			return fmt.Errorf("unexpected owner of policy heartbeat %q", name)
		}
		next.ResourceVersion = p.last.ResourceVersion
		p.last, err = p.leases.Update(ctx, next, metav1.UpdateOptions{})
	}
	if err != nil {
		p.last = nil
	}
	return err
}

func ownedBy(lease *coordinationv1.Lease, name string, uid types.UID) bool {
	if lease == nil || uid == "" || lease.DeletionTimestamp != nil || len(lease.OwnerReferences) != 1 {
		return false
	}
	owner := lease.OwnerReferences[0]
	return owner.APIVersion == "v1" && owner.Kind == "Node" && owner.Name == name && owner.UID == uid
}

func Fresh(lease *coordinationv1.Lease, node *corev1.Node, now time.Time) bool {
	if !ownedBy(lease, node.Name, node.UID) || lease.Name != Name(node.UID) || lease.Labels[Label] != "true" ||
		ptr.Deref(lease.Spec.HolderIdentity, "") != string(node.UID) || lease.Spec.RenewTime == nil ||
		ptr.Deref(lease.Spec.LeaseDurationSeconds, 0) != int32(Duration/time.Second) {
		return false
	}
	age := now.Sub(lease.Spec.RenewTime.Time)
	return age >= -2*time.Second && age < Duration
}
