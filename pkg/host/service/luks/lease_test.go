// Copyright 2026 NetApp, Inc. All Rights Reserved.

package luks

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/netapp/trident/pkg/host/adapter/block"
	"github.com/netapp/trident/pkg/locks/distlock"
)

const leaseNamespace = "trident"

type leaseProvider struct {
	cs   *fake.Clientset
	host string
}

func (p leaseProvider) Locker(_ context.Context, volumeID string) (distlock.Locker, error) {
	client := p.cs.CoordinationV1().Leases(leaseNamespace)
	return distlock.NewLeaseLock(client, leaseNamespace, p.host, volumeID), nil
}

// hostService returns a service for one host that shares the fake API server with the other hosts.
func hostService(cs *fake.Clientset, host string, blk block.Adapter, crypt *deviceCrypt) *service {
	h := NewHelper(noopRecorder{}, leaseProvider{cs: cs, host: host})
	return &service{block: blk, crypt: crypt, helper: h}
}

func leaseHolder(t *testing.T, cs *fake.Clientset) string {
	t.Helper()
	l, err := cs.CoordinationV1().Leases(leaseNamespace).Get(context.Background(), testVolume.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, l.Spec.HolderIdentity)
	return *l.Spec.HolderIdentity
}

// A failed critical section keeps the lease, so another host cannot run until the holder succeeds or the
// device is found gone.
func TestLease_StickyAcrossHosts(t *testing.T) {
	ctx := context.Background()
	const mapperUUID = "CRYPT-LUKS2-x"

	t.Run("a failed close leaves a lease that blocks the other host", func(t *testing.T) {
		cs := fake.NewSimpleClientset()
		a := hostService(cs, "node-a", &cryptBlock{}, &deviceCrypt{closeErr: errors.New("boom")})
		b := hostService(cs, "node-b", &cryptBlock{}, &deviceCrypt{})

		require.ErrorIs(t, a.EnsureClose(ctx, testVolume, mapperUUID, true), distlock.ErrCriticalSectionFailed)
		assert.Equal(t, "node-a", leaseHolder(t, cs))

		assert.ErrorIs(t, b.EnsureClose(ctx, testVolume, mapperUUID, true), distlock.ErrLockAcquireConflict)
	})

	t.Run("the holder re-enters, succeeds and releases the lease", func(t *testing.T) {
		cs := fake.NewSimpleClientset()
		crypt := &deviceCrypt{closeErr: errors.New("boom")}
		a := hostService(cs, "node-a", &cryptBlock{}, crypt)
		b := hostService(cs, "node-b", &cryptBlock{}, &deviceCrypt{})
		require.Error(t, a.EnsureClose(ctx, testVolume, mapperUUID, true))

		crypt.closeErr = nil
		require.NoError(t, a.EnsureClose(ctx, testVolume, mapperUUID, true))

		leases, err := cs.CoordinationV1().Leases(leaseNamespace).List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		assert.Empty(t, leases.Items)
		assert.NoError(t, b.EnsureClose(ctx, testVolume, mapperUUID, true))
	})

	t.Run("a close that finds the device gone clears the holder's lease", func(t *testing.T) {
		cs := fake.NewSimpleClientset()
		a := hostService(cs, "node-a", &cryptBlock{}, &deviceCrypt{closeErr: errors.New("boom")})
		require.Error(t, a.EnsureClose(ctx, testVolume, mapperUUID, true))
		gone := hostService(cs, "node-a", &resolveBlock{}, &deviceCrypt{})
		b := hostService(cs, "node-b", &cryptBlock{}, &deviceCrypt{})

		require.NoError(t, gone.EnsureClose(ctx, testVolume, mapperUUID, true))

		assert.NoError(t, b.EnsureClose(ctx, testVolume, mapperUUID, true))
	})

	t.Run("invalid input takes no lease, a failed EnsureDevice leaves one", func(t *testing.T) {
		cs := fake.NewSimpleClientset()
		crypt := &deviceCrypt{isLUKS: true, openErr: errors.New("open failed")}
		a := hostService(cs, "node-a", &cryptBlock{}, crypt)
		b := hostService(cs, "node-b", &cryptBlock{}, &deviceCrypt{isLUKS: true, mapperOpen: true})
		secrets := SecretInfo{Current: Secret{Name: "current", Passphrase: "pass"}}

		_, err := a.EnsureDevice(ctx, "/dev/nvme0n1", testVolume, SecretInfo{}, nil)
		require.ErrorIs(t, err, ErrEmptyPassphrase)
		leases, listErr := cs.CoordinationV1().Leases(leaseNamespace).List(ctx, metav1.ListOptions{})
		require.NoError(t, listErr)
		assert.Empty(t, leases.Items)

		_, err = a.EnsureDevice(ctx, "/dev/nvme0n1", testVolume, secrets, nil)
		require.Error(t, err)
		assert.Equal(t, "node-a", leaseHolder(t, cs))
		_, err = b.EnsureDevice(ctx, "/dev/nvme0n1", testVolume, secrets, nil)
		assert.ErrorIs(t, err, distlock.ErrLockAcquireConflict)
	})
}
