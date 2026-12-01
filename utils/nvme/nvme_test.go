// Copyright 2023 NetApp, Inc. All Rights Reserved.

package nvme

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/netapp/trident/utils/models"
)

var (
	testSubsystem1 = NVMeSubsystem{NQN: "nqn1", Paths: []Path{{Address: "traddr=1.1.1.1,trsvcid=4420"}}}
	testSubsystem2 = NVMeSubsystem{NQN: "nqn2", Paths: []Path{{Address: "traddr=2.2.2.2,trsvcid=4420"}}}
)

func TestExtractIPFromNVMeAddress(t *testing.T) {
	ubuntuAddress := "traddr=10.193.108.74 trsvcid=4420"
	rhelAddress := "traddr=10.193.108.74,trsvcid=4420"

	lif1 := extractIPFromNVMeAddress(ubuntuAddress)
	lif2 := extractIPFromNVMeAddress(rhelAddress)

	assert.Equal(t, lif1, "10.193.108.74")
	assert.Equal(t, lif2, "10.193.108.74")
}

func TestNVMeSessions_AddNVMeSession(t *testing.T) {
	ns := NVMeSessions{}

	ns.AddNVMeSession(testSubsystem1, []string{})
	sd := ns.Info[testSubsystem1.NQN]

	assert.True(t, ns.CheckNVMeSessionExists(testSubsystem1.NQN), "Failed to add NVMe session.")
	assert.False(t, sd.IsTargetIPPresent("2.2.2.2"), "Target IP found.")

	// Adding the same subsystem with new targetIPs in the same session.
	ns.AddNVMeSession(testSubsystem1, []string{"2.2.2.2"})

	assert.True(t, ns.CheckNVMeSessionExists(testSubsystem1.NQN), "Failed to add NVMe session.")
	assert.True(t, sd.IsTargetIPPresent("2.2.2.2"), "Target IP not found.")
}

func TestNVMeSessionData_RemoveTargetIP(t *testing.T) {
	sessionData := &NVMeSessionData{NVMeTargetIPs: []string{"1.1.1.1", "2.2.2.2", "1.1.1.1"}}

	sessionData.RemoveTargetIP("1.1.1.1")

	assert.Equal(t, []string{"2.2.2.2"}, sessionData.NVMeTargetIPs)
}

// RemoveTargetIP must build a new slice rather than compact in place, because any other holder of
// the session's target IP slice would otherwise observe shifted entries.
func TestNVMeSessionData_RemoveTargetIPLeavesExistingReferenceIntact(t *testing.T) {
	sessionData := NewNVMeSessionData(testSubsystem1, []string{"1.1.1.1", "2.2.2.2"})
	existingReference := sessionData.NVMeTargetIPs

	sessionData.RemoveTargetIP("1.1.1.1")

	assert.Equal(t, []string{"2.2.2.2"}, sessionData.NVMeTargetIPs)
	assert.Equal(t, []string{"1.1.1.1", "2.2.2.2"}, existingReference,
		"compacting in place corrupted a pre-existing reference to the target IP slice")
}

// NewNVMeSessionData must copy the caller's slice. Retaining it lets a later AddTargetIP append
// into the caller's spare capacity and overwrite memory the caller still owns.
func TestNVMeSessionData_NewNVMeSessionDataCopiesTargetIPs(t *testing.T) {
	callerIPs := make([]string, 1, 4)
	callerIPs[0] = "1.1.1.1"

	sessionData := NewNVMeSessionData(testSubsystem1, callerIPs)
	sessionData.AddTargetIP("2.2.2.2")

	assert.Equal(t, []string{"1.1.1.1", "2.2.2.2"}, sessionData.NVMeTargetIPs)
	assert.Equal(t, "", callerIPs[:cap(callerIPs)][1],
		"AddTargetIP wrote into the caller's spare capacity, so the constructor retained its slice")
}

func TestNVMeSessions_RemoveNVMeSession(t *testing.T) {
	ns := NVMeSessions{}
	assert.False(t, ns.CheckNVMeSessionExists(testSubsystem1.NQN), "NVMe session found.")

	ns.AddNVMeSession(testSubsystem1, []string{})
	assert.True(t, ns.CheckNVMeSessionExists(testSubsystem1.NQN), "NVMe session not found.")

	ns.RemoveNVMeSession(testSubsystem1.NQN)
	assert.False(t, ns.CheckNVMeSessionExists(testSubsystem1.NQN), "NVMe session still exists.")
}

func TestNVMeSessions_ResetRemediationForAll(t *testing.T) {
	ns := NewNVMeSessions()

	ns.AddNVMeSession(testSubsystem1, []string{})
	sd := ns.Info[testSubsystem1.NQN]
	sd.SetRemediation(ConnectOp)

	ns.ResetRemediationForAll()

	assert.Equal(t, NoOp, sd.Remediation, "Failed to update remediation.")
}

func TestSortSubsystemsUsingSessions(t *testing.T) {
	oldSubs := []NVMeSubsystem{testSubsystem1, testSubsystem2}
	ns := NewNVMeSessions()
	newSubs := make([]NVMeSubsystem, len(oldSubs))
	copy(newSubs, oldSubs)

	SortSubsystemsUsingSessions(newSubs, ns)

	assert.Equal(t, oldSubs, newSubs, "Subsystems are not same.")

	// Adding the subsystems to the NVMe sessions and modifying their access times.
	for index, sub := range oldSubs {
		ns.AddNVMeSession(sub, []string{})
		ns.Info[sub.NQN].LastAccessTime = time.UnixMicro(int64(100 - index))
	}

	SortSubsystemsUsingSessions(newSubs, ns)

	assert.Equal(t, oldSubs[1], newSubs[0], "Subsystem mismatch.")
	assert.Equal(t, oldSubs[0], newSubs[1], "Subsystem mismatch.")
}

func TestNVMeHandler_AddPublishedNVMeSession(t *testing.T) {
	nh := NewNVMeHandler()
	volPubInfo := &models.VolumePublishInfo{}
	volPubInfo.NVMeSubsystemNQN = testSubsystem1.NQN

	// Uninitialized published sessions case.
	var pubSessions *NVMeSessions
	nh.AddPublishedNVMeSession(pubSessions, volPubInfo)

	assert.Nil(t, pubSessions, "Published sessions initialized.")

	// Initialized published sessions case.
	pubSessions = NewNVMeSessions()
	nh.AddPublishedNVMeSession(pubSessions, volPubInfo)

	assert.True(t, pubSessions.CheckNVMeSessionExists(testSubsystem1.NQN), "NVMe session not found.")
}

func TestNVMeSessions_AddNamespaceToSession(t *testing.T) {
	var pubSessions *NVMeSessions
	// Uninitialized published session case.
	pubSessions.AddNamespaceToSession("testNQN", "testUUID", nil)
	c := pubSessions.GetNamespaceCountForSession("testNQN")
	assert.Equal(t, c, 0, "unexpected namespaces surfaced")

	// subsystem not found case
	pubSessions = NewNVMeSessions()
	pubSessions.Info["testNQN"] = &NVMeSessionData{
		Subsystem:      NVMeSubsystem{},
		Namespaces:     nil,
		NVMeTargetIPs:  nil,
		LastAccessTime: time.Time{},
		Remediation:    0,
	}
	pubSessions.AddNamespaceToSession("testNQN-nonexistent", "testUUID", nil)
	c = pubSessions.GetNamespaceCountForSession("testNQN-nonexistent")
	assert.Zero(t, c, "expected no namespaces.")

	// add namespace case
	pubSessions.AddNamespaceToSession("testNQN", "testUUID", nil)
	c = pubSessions.GetNamespaceCountForSession("testNQN")
	assert.Equal(t, c, 1, "expected only one namespace")
}

func TestNVMeSessions_RemoveNamespaceFromSession(t *testing.T) {
	var pubSessions *NVMeSessions
	// Uninitialized published session case.
	pubSessions.RemoveNamespaceFromSession("testNQN", "testUUID")

	// subsystem not found case
	pubSessions = NewNVMeSessions()
	pubSessions.Info["testNQN"] = &NVMeSessionData{}
	pubSessions.RemoveNamespaceFromSession("testNQN-nonexistent", "testUUID")

	pubSessions.RemoveNamespaceFromSession("testNQN", "testUUID")
}

func TestNVMeSessions_RemoveTargetIPsFromSession(t *testing.T) {
	var pubSessions *NVMeSessions
	// Uninitialized published session case.
	pubSessions.RemoveTargetIPsFromSession("testNQN", []string{"1.1.1.1"})

	// Subsystem not found case.
	pubSessions = NewNVMeSessions()
	pubSessions.AddNVMeSession(testSubsystem1, []string{"1.1.1.1", "2.2.2.2"})
	pubSessions.RemoveTargetIPsFromSession("testNQN-nonexistent", []string{"1.1.1.1"})

	assert.Equal(t, []string{"1.1.1.1", "2.2.2.2"}, pubSessions.Info[testSubsystem1.NQN].NVMeTargetIPs,
		"Removed a target IP from the wrong subsystem.")

	// An IP that was never recorded is a no-op rather than an error.
	pubSessions.RemoveTargetIPsFromSession(testSubsystem1.NQN, []string{"9.9.9.9"})

	assert.Equal(t, []string{"1.1.1.1", "2.2.2.2"}, pubSessions.Info[testSubsystem1.NQN].NVMeTargetIPs,
		"Removing an absent target IP changed the list.")

	// Removing leaves the surviving IPs, in order.
	pubSessions.AddNVMeSession(testSubsystem1, []string{"3.3.3.3"})
	pubSessions.RemoveTargetIPsFromSession(testSubsystem1.NQN, []string{"1.1.1.1", "3.3.3.3"})

	assert.Equal(t, []string{"2.2.2.2"}, pubSessions.Info[testSubsystem1.NQN].NVMeTargetIPs,
		"Unexpected target IPs remain.")
}

func TestNVMeHandler_RemovePublishedNVMeSession(t *testing.T) {
	nh := NewNVMeHandler()
	volPubInfo := &models.VolumePublishInfo{}
	volPubInfo.NVMeSubsystemNQN = testSubsystem1.NQN

	// Uninitialized published sessions case.
	var pubSessions *NVMeSessions
	disconnect := nh.RemovePublishedNVMeSession(pubSessions, testSubsystem1.NQN, "test")

	assert.Nil(t, pubSessions, "Published sessions initialized.")
	assert.False(t, disconnect, "Don't disconnect subsystem.")

	// Initialized published sessions case.
	pubSessions = NewNVMeSessions()
	nh.AddPublishedNVMeSession(pubSessions, volPubInfo)
	disconnect = nh.RemovePublishedNVMeSession(pubSessions, testSubsystem1.NQN, volPubInfo.NVMeNamespaceUUID)

	assert.False(t, pubSessions.CheckNVMeSessionExists(testSubsystem1.NQN), "NVMe session not deleted.")
	assert.True(t, disconnect, "Disconnect subsystem.")
}

// A published namespace's target IPs must outlive another namespace's removal, since
// NVMeTargetIPs is a subsystem-wide set that several namespaces can claim independently.
func TestNVMeHandler_RemovePublishedNVMeSession_TargetIPOwnership(t *testing.T) {
	tests := map[string]struct {
		remainingTargetIPs []string
		expectedTargetIPs  []string
		expectDisconnect   bool
	}{
		"target IP claimed by a remaining namespace is kept": {
			remainingTargetIPs: []string{"1.1.1.1", "2.2.2.2"},
			expectedTargetIPs:  []string{"1.1.1.1", "2.2.2.2"},
		},
		"target IP claimed only by the departing namespace is dropped": {
			remainingTargetIPs: []string{"1.1.1.1"},
			expectedTargetIPs:  []string{"1.1.1.1"},
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			nh := NewNVMeHandler()
			pubSessions := NewNVMeSessions()

			remaining := &models.VolumePublishInfo{}
			remaining.NVMeSubsystemNQN = testSubsystem1.NQN
			remaining.NVMeNamespaceUUID = "remaining-namespace"
			remaining.NVMeTargetIPs = params.remainingTargetIPs
			nh.AddPublishedNVMeSession(pubSessions, remaining)

			departing := &models.VolumePublishInfo{}
			departing.NVMeSubsystemNQN = testSubsystem1.NQN
			departing.NVMeNamespaceUUID = "departing-namespace"
			departing.NVMeTargetIPs = []string{"1.1.1.1", "2.2.2.2"}
			nh.AddPublishedNVMeSession(pubSessions, departing)

			disconnect := nh.RemovePublishedNVMeSession(pubSessions, testSubsystem1.NQN, departing.NVMeNamespaceUUID)

			assert.False(t, disconnect, "A remaining namespace must prevent disconnect.")
			assert.Equal(t, params.expectedTargetIPs, pubSessions.Info[testSubsystem1.NQN].NVMeTargetIPs)
		})
	}
}

// Removing the last namespace drops the whole session, target IP claims included.
func TestNVMeHandler_RemovePublishedNVMeSession_LastNamespaceRemovesSession(t *testing.T) {
	nh := NewNVMeHandler()
	pubSessions := NewNVMeSessions()

	volPubInfo := &models.VolumePublishInfo{}
	volPubInfo.NVMeSubsystemNQN = testSubsystem1.NQN
	volPubInfo.NVMeNamespaceUUID = "only-namespace"
	volPubInfo.NVMeTargetIPs = []string{"1.1.1.1", "2.2.2.2"}
	nh.AddPublishedNVMeSession(pubSessions, volPubInfo)

	disconnect := nh.RemovePublishedNVMeSession(pubSessions, testSubsystem1.NQN, volPubInfo.NVMeNamespaceUUID)

	assert.True(t, disconnect, "Removing the last namespace must signal disconnect.")
	assert.False(t, pubSessions.CheckNVMeSessionExists(testSubsystem1.NQN))
}

func TestNVMeSessionData_RemoveTargetIPDoesNotMutateCallerSlice(t *testing.T) {
	nh := NewNVMeHandler()
	pubSessions := NewNVMeSessions()
	targetIPs := []string{"1.1.1.1", "2.2.2.2"}

	departing := &models.VolumePublishInfo{
		VolumeAccessInfo: models.VolumeAccessInfo{
			NVMeAccessInfo: models.NVMeAccessInfo{
				NVMeSubsystemNQN:  testSubsystem1.NQN,
				NVMeNamespaceUUID: "departing-namespace",
				NVMeTargetIPs:     targetIPs,
			},
		},
	}
	remaining := &models.VolumePublishInfo{
		VolumeAccessInfo: models.VolumeAccessInfo{
			NVMeAccessInfo: models.NVMeAccessInfo{
				NVMeSubsystemNQN:  testSubsystem1.NQN,
				NVMeNamespaceUUID: "remaining-namespace",
				NVMeTargetIPs:     []string{"2.2.2.2"},
			},
		},
	}
	nh.AddPublishedNVMeSession(pubSessions, departing)
	nh.AddPublishedNVMeSession(pubSessions, remaining)

	nh.RemovePublishedNVMeSession(pubSessions, testSubsystem1.NQN, departing.NVMeNamespaceUUID)

	assert.Equal(t, []string{"1.1.1.1", "2.2.2.2"}, targetIPs)
	assert.Equal(t, []string{"2.2.2.2"}, pubSessions.Info[testSubsystem1.NQN].NVMeTargetIPs)
}

func TestNVMeHandler_AddPublishedNVMeSession_ShrinkingClaimDropsUnusedTargetIP(t *testing.T) {
	nh := NewNVMeHandler()
	pubSessions := NewNVMeSessions()
	publishInfo := &models.VolumePublishInfo{
		VolumeAccessInfo: models.VolumeAccessInfo{
			NVMeAccessInfo: models.NVMeAccessInfo{
				NVMeSubsystemNQN:  testSubsystem1.NQN,
				NVMeNamespaceUUID: "namespace",
				NVMeTargetIPs:     []string{"1.1.1.1", "2.2.2.2"},
			},
		},
	}
	nh.AddPublishedNVMeSession(pubSessions, publishInfo)

	publishInfo.NVMeTargetIPs = []string{"1.1.1.1"}
	nh.AddPublishedNVMeSession(pubSessions, publishInfo)

	assert.Equal(t, []string{"1.1.1.1"}, pubSessions.Info[testSubsystem1.NQN].NVMeTargetIPs)
}

func TestNVMeHandler_AddPublishedNVMeSession_ShrinkingClaimKeepsSharedTargetIP(t *testing.T) {
	nh := NewNVMeHandler()
	pubSessions := NewNVMeSessions()
	first := &models.VolumePublishInfo{
		VolumeAccessInfo: models.VolumeAccessInfo{
			NVMeAccessInfo: models.NVMeAccessInfo{
				NVMeSubsystemNQN:  testSubsystem1.NQN,
				NVMeNamespaceUUID: "first-namespace",
				NVMeTargetIPs:     []string{"1.1.1.1", "2.2.2.2"},
			},
		},
	}
	second := &models.VolumePublishInfo{
		VolumeAccessInfo: models.VolumeAccessInfo{
			NVMeAccessInfo: models.NVMeAccessInfo{
				NVMeSubsystemNQN:  testSubsystem1.NQN,
				NVMeNamespaceUUID: "second-namespace",
				NVMeTargetIPs:     []string{"1.1.1.1", "2.2.2.2"},
			},
		},
	}
	nh.AddPublishedNVMeSession(pubSessions, first)
	nh.AddPublishedNVMeSession(pubSessions, second)

	first.NVMeTargetIPs = []string{"1.1.1.1"}
	nh.AddPublishedNVMeSession(pubSessions, first)

	assert.Equal(t, []string{"1.1.1.1", "2.2.2.2"}, pubSessions.Info[testSubsystem1.NQN].NVMeTargetIPs)
}

// A re-published namespace replaces its own claim, so a target IP it no longer declares is
// dropped once no other namespace claims it.
func TestNVMeHandler_AddPublishedNVMeSession_ReplacesNamespaceTargetIPClaim(t *testing.T) {
	nh := NewNVMeHandler()
	pubSessions := NewNVMeSessions()

	volPubInfo := &models.VolumePublishInfo{}
	volPubInfo.NVMeSubsystemNQN = testSubsystem1.NQN
	volPubInfo.NVMeNamespaceUUID = "namespace"
	volPubInfo.NVMeTargetIPs = []string{"1.1.1.1"}
	nh.AddPublishedNVMeSession(pubSessions, volPubInfo)

	volPubInfo.NVMeTargetIPs = []string{"1.1.1.1", "2.2.2.2"}
	nh.AddPublishedNVMeSession(pubSessions, volPubInfo)

	assert.Equal(t, []string{"1.1.1.1", "2.2.2.2"}, pubSessions.Info[testSubsystem1.NQN].NVMeTargetIPs)

	pubSessions.RemoveNamespaceFromSession(testSubsystem1.NQN, volPubInfo.NVMeNamespaceUUID)

	assert.Empty(t, pubSessions.Info[testSubsystem1.NQN].NVMeTargetIPs)
}

func TestNVMeHandler_InspectNVMeSessions_EmptyPublishedSessions(t *testing.T) {
	nh := NewNVMeHandler()
	pubSessions := NewNVMeSessions()

	subs := nh.InspectNVMeSessions(context.Background(), pubSessions, nil)

	assert.Equal(t, 0, len(subs), "Got few subsystems even though nothing is published.")
}

func TestNVMeHandler_InspectNVMeSessions_NilPublishedSessionData(t *testing.T) {
	nh := NewNVMeHandler()
	pubSessions := NewNVMeSessions()
	pubSessions.Info[testSubsystem1.NQN] = nil

	subs := nh.InspectNVMeSessions(context.Background(), pubSessions, nil)

	assert.Equal(t, 0, len(subs), "Valid published session found.")
}

func TestNVMeHandler_InspectNVMeSessions_PublishedNotPresentInCurrent(t *testing.T) {
	nh := NewNVMeHandler()
	pubSessions := NewNVMeSessions()
	currSessions := NewNVMeSessions()
	pubSessions.AddNVMeSession(testSubsystem1, []string{})

	subs := nh.InspectNVMeSessions(context.Background(), pubSessions, currSessions)

	assert.Equal(t, 0, len(subs), "Published session found in current session list.")
}

func TestNVMeHandler_InspectNVMeSessions_NilCurrentSessionData(t *testing.T) {
	nh := NewNVMeHandler()
	pubSessions := NewNVMeSessions()
	currSessions := NewNVMeSessions()
	pubSessions.AddNVMeSession(testSubsystem1, []string{})
	currSessions.Info[testSubsystem1.NQN] = nil

	subs := nh.InspectNVMeSessions(context.Background(), pubSessions, currSessions)

	assert.Equal(t, 0, len(subs), "Published session found in current with a valid entry.")
}

func TestNVMeHandler_InspectNVMeSessions_DisconnectedSubsystem(t *testing.T) {
	nh := NewNVMeHandler()
	pubSessions := NewNVMeSessions()
	currSessions := NewNVMeSessions()
	pubSessions.AddNVMeSession(testSubsystem1, []string{"1.1.1.1"})
	currSessions.AddNVMeSession(NVMeSubsystem{NQN: testSubsystem1.NQN}, []string{})

	subs := nh.InspectNVMeSessions(context.Background(), pubSessions, currSessions)

	assert.Equal(t, 0, len(subs), "Disconnected subsystem present in subsystems to fix.")
}

func TestNVMeHandler_InspectNVMeSessions_PartiallyConnectedSubsystem(t *testing.T) {
	nh := NewNVMeHandler()
	pubSessions := NewNVMeSessions()
	currSessions := NewNVMeSessions()
	pubSessions.AddNVMeSession(testSubsystem1, []string{"1.1.1.1", "2.2.2.2"})
	currSessions.AddNVMeSession(testSubsystem1, []string{})

	subs := nh.InspectNVMeSessions(context.Background(), pubSessions, currSessions)

	assert.Equal(t, 1, len(subs), "No subsystems found.")
	assert.Equal(t, testSubsystem1, subs[0], "No subsystems found which needs remediation.")
	assert.Equal(t, ConnectOp, pubSessions.Info[testSubsystem1.NQN].Remediation, "Remediation not set.")
}

func TestNVMeHandler_InspectNVMeSessions_AllDesiredPathsPresent(t *testing.T) {
	nh := NewNVMeHandler()
	pubSessions := NewNVMeSessions()
	currSessions := NewNVMeSessions()
	pubSessions.AddNVMeSession(testSubsystem1, []string{"1.1.1.1"})
	currSessions.AddNVMeSession(testSubsystem1, []string{})

	subs := nh.InspectNVMeSessions(context.Background(), pubSessions, currSessions)

	assert.Empty(t, subs, "A subsystem with all desired paths should not need remediation.")
}

func TestNVMeHandler_InspectNVMeSessions_UnrelatedPathPresent(t *testing.T) {
	nh := NewNVMeHandler()
	pubSessions := NewNVMeSessions()
	currSessions := NewNVMeSessions()
	pubSessions.AddNVMeSession(testSubsystem1, []string{"2.2.2.2"})
	currSessions.AddNVMeSession(
		NVMeSubsystem{
			NQN:   testSubsystem1.NQN,
			Paths: []Path{{Address: "traddr=3.3.3.3,trsvcid=4420"}},
		},
		[]string{},
	)

	subs := nh.InspectNVMeSessions(context.Background(), pubSessions, currSessions)

	assert.Len(t, subs, 1, "An established subsystem should heal missing desired paths.")
	assert.Equal(t, currSessions.Info[testSubsystem1.NQN].Subsystem, subs[0])
	assert.Equal(t, ConnectOp, pubSessions.Info[testSubsystem1.NQN].Remediation)
}

func TestNVMeHandler_RectifyNVMeSession(t *testing.T) {
	nh := NewNVMeHandler()
	pubSessions := NewNVMeSessions()

	// Empty published sessions case.
	nh.RectifyNVMeSession(context.Background(), testSubsystem1, pubSessions)

	// Nil published session data case.
	pubSessions.Info[testSubsystem1.NQN] = nil
	nh.RectifyNVMeSession(context.Background(), testSubsystem1, pubSessions)

	// NoOp remediation case.
	pubSessions.RemoveNVMeSession(testSubsystem1.NQN)
	pubSessions.AddNVMeSession(testSubsystem1, []string{})
	nh.RectifyNVMeSession(context.Background(), testSubsystem1, pubSessions)

	// Happy path connect remediation
	pubSessions.RemoveNVMeSession(testSubsystem1.NQN)
	pubSessions.AddNVMeSession(testSubsystem1, []string{})
	pubSessions.Info[testSubsystem1.NQN].Remediation = ConnectOp
	nh.RectifyNVMeSession(context.Background(), testSubsystem1, pubSessions)
}

func TestNVMeHandler_PopulateCurrentNVMeSessions_NilCurrentSessions(t *testing.T) {
	nh := NewNVMeHandler()

	err := nh.PopulateCurrentNVMeSessions(context.Background(), nil)

	assert.ErrorContains(t, err, "current NVMeSessions not initialized",
		"Populated current sessions successfully.")
}

func TestNVMeSubsystem_NetworkPathComparisons(t *testing.T) {
	tests := map[string]struct {
		paths           []Path
		targetIPs       []string
		expectedMissing []string
		expectedLive    bool
	}{
		"all desired paths present": {
			paths: []Path{
				{Address: "traddr=10.193.108.74,trsvcid=4420", State: PathStateLive},
				{Address: "traddr=10.193.108.75,trsvcid=4420", State: PathStateLive},
			},
			targetIPs:    []string{"10.193.108.74", "10.193.108.75"},
			expectedLive: true,
		},
		"stale extra path and missing desired path": {
			paths: []Path{
				{Address: "traddr=10.193.108.74,trsvcid=4420", State: PathStateLive},
				{Address: "traddr=10.193.108.76,trsvcid=4420", State: PathStateLive},
			},
			targetIPs:       []string{"10.193.108.74", "10.193.108.75"},
			expectedMissing: []string{"10.193.108.75"},
			expectedLive:    true,
		},
		"no desired path present": {
			paths:           []Path{{Address: "traddr=10.193.108.76,trsvcid=4420", State: PathStateLive}},
			targetIPs:       []string{"10.193.108.74", "10.193.108.75"},
			expectedMissing: []string{"10.193.108.74", "10.193.108.75"},
		},
		"no desired paths": {
			paths:     []Path{{Address: "traddr=10.193.108.74,trsvcid=4420", State: PathStateLive}},
			targetIPs: nil,
		},
		"live path to one desired IP, connecting path to the other": {
			paths: []Path{
				{Address: "traddr=10.193.108.74,trsvcid=4420", State: PathStateLive},
				{Address: "traddr=10.193.108.75,trsvcid=4420", State: PathStateConnecting},
			},
			targetIPs:    []string{"10.193.108.74", "10.193.108.75"},
			expectedLive: true,
		},
		"live path to one desired IP, deleting path to the other": {
			paths: []Path{
				{Address: "traddr=10.193.108.74,trsvcid=4420", State: PathStateLive},
				{Address: "traddr=10.193.108.75,trsvcid=4420", State: PathStateDeleting},
			},
			targetIPs:       []string{"10.193.108.74", "10.193.108.75"},
			expectedMissing: []string{"10.193.108.75"},
			expectedLive:    true,
		},
		"only controllers to the desired IPs are connecting": {
			paths: []Path{
				{Address: "traddr=10.193.108.74,trsvcid=4420", State: PathStateConnecting},
				{Address: "traddr=10.193.108.75,trsvcid=4420", State: PathStateConnecting},
			},
			targetIPs: []string{"10.193.108.74", "10.193.108.75"},
		},
		"only controllers to the desired IPs are gone": {
			paths: []Path{
				{Address: "traddr=10.193.108.74,trsvcid=4420", State: PathStateDead},
				{Address: "traddr=10.193.108.75,trsvcid=4420", State: PathStateDeletingNoIO},
			},
			targetIPs:       []string{"10.193.108.74", "10.193.108.75"},
			expectedMissing: []string{"10.193.108.74", "10.193.108.75"},
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			subsystem := NVMeSubsystem{Paths: params.paths}

			assert.Equal(t, params.expectedMissing, subsystem.MissingNetworkPaths(params.targetIPs))
			assert.Equal(t, params.expectedLive, subsystem.AnyNetworkPathLive(params.targetIPs))
		})
	}
}

func TestPathState_Classification(t *testing.T) {
	tests := map[string]struct {
		state           string
		expectedLive    bool
		expectedGone    bool
		expectedPresent bool
	}{
		"live":                    {state: PathStateLive, expectedLive: true, expectedPresent: true},
		"new":                     {state: PathStateNew, expectedPresent: true},
		"connecting":              {state: PathStateConnecting, expectedPresent: true},
		"resetting":               {state: PathStateResetting, expectedPresent: true},
		"deleting":                {state: PathStateDeleting, expectedGone: true},
		"deleting (no IO)":        {state: PathStateDeletingNoIO, expectedGone: true},
		"dead":                    {state: PathStateDead, expectedGone: true},
		"unrecognized state":      {state: "something-new", expectedPresent: true},
		"state could not be read": {state: "", expectedPresent: true},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			path := Path{Address: "traddr=10.193.108.74,trsvcid=4420", State: params.state}
			subsystem := NVMeSubsystem{Paths: []Path{path}}

			assert.Equal(t, params.expectedLive, path.isLive())
			assert.Equal(t, params.expectedGone, path.isGone())
			assert.Equal(t, params.expectedPresent, subsystem.IsNetworkPathPresent("10.193.108.74"))
			assert.Equal(t, params.expectedLive, subsystem.AnyNetworkPathLive([]string{"10.193.108.74"}))
			assert.False(t, subsystem.IsNetworkPathPresent("10.193.108.75"), "A different IP must not match.")
		})
	}
}

func TestNVMeHandler_InspectNVMeSessions_ControllerStates(t *testing.T) {
	tests := map[string]struct {
		state        string
		expectRepair bool
	}{
		"live":             {state: PathStateLive},
		"connecting":       {state: PathStateConnecting},
		"resetting":        {state: PathStateResetting},
		"deleting":         {state: PathStateDeleting, expectRepair: true},
		"deleting (no IO)": {state: PathStateDeletingNoIO, expectRepair: true},
		"dead":             {state: PathStateDead, expectRepair: true},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			nh := NewNVMeHandler()
			pubSessions := NewNVMeSessions()
			currSessions := NewNVMeSessions()
			pubSessions.AddNVMeSession(testSubsystem1, []string{"1.1.1.1"})
			currSessions.AddNVMeSession(
				NVMeSubsystem{
					NQN:   testSubsystem1.NQN,
					Paths: []Path{{Address: "traddr=1.1.1.1,trsvcid=4420", State: params.state}},
				},
				[]string{},
			)

			subs := nh.InspectNVMeSessions(context.Background(), pubSessions, currSessions)

			if params.expectRepair {
				assert.Len(t, subs, 1, "A desired path whose controller is gone should be reconnected.")
				assert.Equal(t, ConnectOp, pubSessions.Info[testSubsystem1.NQN].Remediation)
			} else {
				assert.Empty(t, subs, "A desired path the kernel still owns should not be remediated.")
			}
		})
	}
}

func TestIsNetworkPathPresent(t *testing.T) {
	tests := map[string]struct {
		ip     string
		path   []Path
		expect bool
	}{
		"Ubuntu format": {
			ip: "10.193.108.74",
			path: []Path{
				{Address: "traddr=10.193.108.74 trsvcid=4420"},
			},
			expect: true,
		},
		"RHEL format": {
			ip: "10.193.108.74",
			path: []Path{
				{Address: "traddr=10.193.108.74,trsvcid=4420"},
			},
			expect: true,
		},
		"Invalid format": {
			ip: "1.2.3.4",
			path: []Path{
				{Address: "invalid"},
			},
			expect: false,
		},
		"Not Found": {
			ip: "1.2.3.4",
			path: []Path{
				{Address: "traddr=10.193.108.74,trsvcid=4420"},
			},
			expect: false,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			subsystem := NewNVMeSubsystemDetailed("mock-nqn", "mock-name", params.path, nil, nil)
			isPresent := subsystem.IsNetworkPathPresent(params.ip)
			assert.Equal(t, params.expect, isPresent)
		})
	}
}

func toBytes(data interface{}) []byte {
	bytesBuffer := new(bytes.Buffer)
	json.NewEncoder(bytesBuffer).Encode(data)
	return bytesBuffer.Bytes()
}

func getMockNNVMeDevices() NVMeDevices {
	mockDevices := NVMeDevices{
		Devices: []NVMeDevice{
			{
				Device: "mock-device",
				UUID:   "1234",
			},
		},
	}
	return mockDevices
}

func getMockNvmeListRHELOutput() []byte {
	return []byte(`[
  {
    "HostNQN":"nqn.2014-08.org.mock:uuid:a48f0944-3ab0-4e5b-8019-79192500a44e",
    "Subsystems":[
      {
        "Name":"nvme-subsys0",
        "NQN":"mock-nqn",
        "IOPolicy":"numa",
        "Paths":[
			{"Address": "mock-address-1"},
			{"Address": "mock-address-2"}
		]
      }
    ]
  }
]`)
}

func getMockNvmeListUnuntuOutput() []byte {
	return []byte(`{
    "HostNQN":"nqn.2014-08.org.mock:uuid:a48f0944-3ab0-4e5b-8019-79192500a44e",
    "Subsystems":[
      {
        "Name":"nvme-subsys0",
        "NQN":"mock-nqn",
        "IOPolicy":"numa",
        "Paths":[
			{"Address": "mock-address-1"},
			{"Address": "mock-address-2"}
		]
      }
    ]
  }`)
}

func TestIsNil(t *testing.T) {
	tests := map[string]struct {
		device *NVMeDevice
		expect bool
	}{
		"Nil device": {
			device: nil,
			expect: true,
		},
		"Valid device": {
			device: &NVMeDevice{Device: "mock-device"},
			expect: false,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, params.expect, params.device.IsNil())
		})
	}
}

func TestGetPath(t *testing.T) {
	tests := map[string]struct {
		device *NVMeDevice
		expect string
	}{
		"Valid path": {
			device: &NVMeDevice{Device: "mock-device"},
			expect: "mock-device",
		},
		"Nil device": {
			device: nil,
			expect: "",
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, params.expect, params.device.GetPath(), "Unexpected path found.")
		})
	}
}
