// Copyright 2026 NetApp, Inc. All Rights Reserved.

package crd

import (
	"context"
	crand "crypto/rand"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v4"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	clik8sclient "github.com/netapp/trident/cli/k8s_client"
	"github.com/netapp/trident/frontend/csi/tridentcontroller"
	. "github.com/netapp/trident/logging"
	tridentv1 "github.com/netapp/trident/persistent_store/crd/apis/netapp/v1"
	clientset "github.com/netapp/trident/persistent_store/crd/client/clientset/versioned"
	tridentinformers "github.com/netapp/trident/persistent_store/crd/client/informers/externalversions"
	"github.com/netapp/trident/pkg/convert"
	"github.com/netapp/trident/utils/models"
)

// Timing defaults are vars (not const) so unit tests can shorten waits.
var (
	backupAckPollBase      = 60 * time.Second
	backupAckPollJitter    = 10 * time.Second
	ackInformerSyncTimeout = 30 * time.Second
)

// Publication list tuning. These are vars (not const) so unit tests can shrink pages and waits.
var (
	// publicationListPageSize bounds how many publications one list request returns.
	publicationListPageSize int64 = 500
	// publicationListRetryInterval is the initial wait before repeating a list after a transient failure; later
	// waits grow exponentially.
	publicationListRetryInterval = time.Second
)

const (
	// publicationNodeIDField is the TridentVolumePublication field the CRD declares as selectable.
	publicationNodeIDField = "nodeID"
	// maxPublicationListAttempts bounds how often a publication list is repeated after transient failures.
	maxPublicationListAttempts = 3
)

// How a node lists its publications. The strategy is decided by the first successful or rejected list.
const (
	publicationListUnresolved int32 = iota
	// publicationListSelector asks the API server to return only this node's publications.
	publicationListSelector
	// publicationListPaged lists all publications in pages and filters on the node.
	publicationListPaged
)

// Client implements tridentcontroller.Client via TridentNode / publication CRDs.
type Client struct {
	kubeConfigPath   string
	tridentClient    clientset.Interface
	tridentNamespace string
	kubeClient       kubernetes.Interface
	clientMutex      sync.Mutex

	// publicationListStrategy holds one of the publicationList* values.
	publicationListStrategy atomic.Int32
}

// NewClient returns a CRD-backed controller client for node-side use. The Kubernetes client is created lazily.
func NewClient(kubeConfigPath string) *Client {
	return &Client{kubeConfigPath: kubeConfigPath}
}

func (c *Client) ensureTridentClient() error {
	c.clientMutex.Lock()
	defer c.clientMutex.Unlock()

	if c.tridentClient != nil && c.tridentNamespace != "" {
		return nil
	}

	clients, err := clik8sclient.CreateK8SClients("", c.kubeConfigPath, "")
	if err != nil {
		return err
	}
	c.tridentClient = clients.TridentClient
	c.tridentNamespace = clients.Namespace
	if c.kubeClient == nil && clients.KubeClient != nil {
		c.kubeClient = clients.KubeClient
	}
	return nil
}

// RegisterNode creates or updates the TridentNode CR and waits for controller acknowledgement.
func (c *Client) RegisterNode(
	ctx context.Context, node *models.Node, timeout time.Duration,
) (*tridentcontroller.RegistrationInfo, error) {
	if err := c.ensureTridentClient(); err != nil {
		return nil, err
	}
	nodeCR, err := tridentv1.NewTridentNode(node)
	if err != nil {
		return nil, err
	}
	nodeCR.Spec.ProvisionerReady = convert.ToPtr(false)

	// Apply may populate Status for dual-read conversions; status is controller-owned and must not
	// be established by the node on Create (controller sets it via UpdateStatus).
	nodeCR.Status = tridentv1.TridentNodeStatus{}

	created, err := c.tridentClient.TridentV1().TridentNodes(c.tridentNamespace).Create(
		ctx, nodeCR, metav1.CreateOptions{},
	)
	if err != nil && apierrors.IsAlreadyExists(err) {
		existing, getErr := c.tridentClient.TridentV1().TridentNodes(c.tridentNamespace).Get(
			ctx, nodeCR.Name, metav1.GetOptions{},
		)
		if getErr != nil {
			return nil, getErr
		}
		update := existing.DeepCopy()
		mergeTridentNodeRegistrationSpec(update, nodeCR)
		syncTridentNodeRootFieldsFromSpec(update)
		created, err = c.tridentClient.TridentV1().TridentNodes(c.tridentNamespace).Update(
			ctx, update, metav1.UpdateOptions{},
		)
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}

	waitCtx := ctx
	cancelWait := func() {}
	if timeout > 0 {
		waitCtx, cancelWait = context.WithTimeout(ctx, timeout)
	}
	defer cancelWait()

	ack, err := c.waitForRegistrationInfo(waitCtx, created, timeout)
	if err != nil {
		return nil, err
	}

	return &tridentcontroller.RegistrationInfo{
		TopologyLabels: ack.Status.TopologyLabels,
		LogLevel:       ack.Status.LogLevel,
		LogWorkflows:   ack.Status.LogWorkflows,
		LogLayers:      ack.Status.LogLayers,
	}, nil
}

// mergeTridentNodeRegistrationSpec applies a node re-registration identity refresh onto an
// existing TridentNode spec. dst is the persisted CR; identity is built from local discovery.
// Only node-owned identity fields are updated. spec.provisionerReady is left unchanged so a pod
// restart does not clear MarkNodeCleanupComplete. spec.nodePrep is updated only when discovery
// returns prep data, so an empty local snapshot does not wipe stored prep state.
func mergeTridentNodeRegistrationSpec(dst, identity *tridentv1.TridentNode) {
	dst.Spec.NodeName = identity.Spec.NodeName
	dst.Spec.IQN = identity.Spec.IQN
	dst.Spec.NQN = identity.Spec.NQN
	dst.Spec.IPs = identity.Spec.IPs
	dst.Spec.HostWWPNMap = identity.Spec.HostWWPNMap
	dst.Spec.HostInfo = identity.Spec.HostInfo
	if len(identity.Spec.NodePrep.Raw) > 0 {
		dst.Spec.NodePrep = identity.Spec.NodePrep
	}
}

// syncTridentNodeRootFieldsFromSpec copies node-owned identity from spec onto root-level legacy
// fields after mergeTridentNodeRegistrationSpec. During N+1 dual-write migration, readers may
// still consume root fields; this keeps them aligned with spec. Controller-owned fields
// (publicationState, deleted, logging) are intentionally omitted.
func syncTridentNodeRootFieldsFromSpec(dst *tridentv1.TridentNode) {
	dst.NodeName = dst.Spec.NodeName
	dst.IQN = dst.Spec.IQN
	dst.NQN = dst.Spec.NQN
	dst.IPs = dst.Spec.IPs
	dst.HostWWPNMap = dst.Spec.HostWWPNMap
	dst.NodePrep = dst.Spec.NodePrep
	dst.HostInfo = dst.Spec.HostInfo
}

func isRegistrationComplete(nodeCR *tridentv1.TridentNode) bool {
	return nodeCR != nil && nodeCR.Status.Registered &&
		nodeCR.Status.ObservedGeneration >= nodeCR.GetGeneration()
}

func (c *Client) waitForRegistrationInfo(
	waitCtx context.Context, created *tridentv1.TridentNode, timeout time.Duration,
) (*tridentv1.TridentNode, error) {
	ackCheck := make(chan *tridentv1.TridentNode, 1)
	var watchEvents <-chan *tridentv1.TridentNode
	stopInformer := make(chan struct{})
	defer close(stopInformer)

	informerFactory := tridentinformers.NewSharedInformerFactoryWithOptions(
		c.tridentClient, 0,
		tridentinformers.WithNamespace(c.tridentNamespace),
		tridentinformers.WithTweakListOptions(func(opts *metav1.ListOptions) {
			opts.FieldSelector = fields.OneTermEqualSelector("metadata.name", created.Name).String()
		}),
	)
	nodeInformer := informerFactory.Trident().V1().TridentNodes().Informer()
	_, _ = nodeInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			if nodeCR, ok := obj.(*tridentv1.TridentNode); ok && isRegistrationComplete(nodeCR) {
				select {
				case ackCheck <- nodeCR:
				default:
				}
			}
		},
		UpdateFunc: func(_, newObj interface{}) {
			if nodeCR, ok := newObj.(*tridentv1.TridentNode); ok && isRegistrationComplete(nodeCR) {
				select {
				case ackCheck <- nodeCR:
				default:
				}
			}
		},
	})
	go nodeInformer.Run(stopInformer)

	syncTimeout := ackInformerSyncTimeout
	if timeout > 0 && timeout < ackInformerSyncTimeout {
		syncTimeout = timeout
	}
	syncCtx, cancelSync := context.WithTimeout(waitCtx, syncTimeout)
	defer cancelSync()
	if cache.WaitForCacheSync(syncCtx.Done(), nodeInformer.HasSynced) {
		watchEvents = ackCheck
	} else {
		Logc(waitCtx).Warn("TridentNode informer sync did not complete; continuing with backup polling.")
	}

	firstPollDelay := c.nextBackupAckPollInterval()
	if watchEvents == nil {
		firstPollDelay = 0
	}
	ackPollTimer := time.NewTimer(firstPollDelay)
	defer func() {
		if !ackPollTimer.Stop() {
			select {
			case <-ackPollTimer.C:
			default:
			}
		}
	}()

	for {
		select {
		case <-waitCtx.Done():
			return nil, waitCtx.Err()
		case current := <-watchEvents:
			if isRegistrationComplete(current) {
				return current, nil
			}
		case <-ackPollTimer.C:
			current, getErr := c.tridentClient.TridentV1().TridentNodes(c.tridentNamespace).Get(
				waitCtx, created.Name, metav1.GetOptions{},
			)
			if getErr != nil {
				Logc(waitCtx).WithError(getErr).Debug("Backup registration-ack polling GET failed.")
				ackPollTimer.Reset(c.nextBackupAckPollInterval())
				continue
			}
			if isRegistrationComplete(current) {
				return current, nil
			}
			ackPollTimer.Reset(c.nextBackupAckPollInterval())
		}
	}
}

// randomOffsetUpTo returns a uniform random duration in [0, max) using crypto/rand.
// It adds jitter to backup registration-ack poll intervals so nodes do not resync in lockstep.
func randomOffsetUpTo(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	n, err := crand.Int(crand.Reader, big.NewInt(int64(max)))
	if err != nil {
		Log().WithError(err).Warn("crypto/rand failed for registration ack poll jitter; using minimum offset")
		return 0
	}
	return time.Duration(n.Int64())
}

func (c *Client) nextBackupAckPollInterval() time.Duration {
	span := 2*backupAckPollJitter + time.Nanosecond
	offset := randomOffsetUpTo(span) - backupAckPollJitter
	return backupAckPollBase + offset
}

// isTransientPublicationListError reports whether a publication list can succeed if it is simply repeated: the
// API server is briefly (re)initializing storage for the resource, or a paged list's continue token expired.
func isTransientPublicationListError(err error) bool {
	return apierrors.IsTooManyRequests(err) || apierrors.IsResourceExpired(err) || apierrors.IsGone(err)
}

// listPublicationPages lists TridentVolumePublication CRs in pages and returns those whose NodeID equals nodeName.
// Only matching entries are retained, so memory is bounded by one page plus the node's own publications.
func (c *Client) listPublicationPages(
	ctx context.Context, fieldSelector, nodeName string,
) ([]*tridentv1.TridentVolumePublication, error) {
	var matched []*tridentv1.TridentVolumePublication
	opts := metav1.ListOptions{FieldSelector: fieldSelector, Limit: publicationListPageSize}
	for {
		page, err := c.tridentClient.TridentV1().TridentVolumePublications(c.tridentNamespace).List(ctx, opts)
		if err != nil {
			return nil, err
		}
		for i := range page.Items {
			if page.Items[i].NodeID == nodeName {
				matched = append(matched, page.Items[i])
			}
		}
		if page.Continue == "" {
			return matched, nil
		}
		opts.Continue = page.Continue
	}
}

// listPublications runs listPublicationPages, repeating the whole list with exponential backoff, up to
// maxPublicationListAttempts attempts in total, when the failure is transient. A list is never returned partially.
func (c *Client) listPublications(
	ctx context.Context, fieldSelector, nodeName string,
) ([]*tridentv1.TridentVolumePublication, error) {
	var publications []*tridentv1.TridentVolumePublication
	list := func() error {
		var err error
		publications, err = c.listPublicationPages(ctx, fieldSelector, nodeName)
		if err != nil && !isTransientPublicationListError(err) {
			return backoff.Permanent(err)
		}
		return err
	}

	listBackoff := backoff.NewExponentialBackOff()
	listBackoff.InitialInterval = publicationListRetryInterval
	listBackoff.MaxElapsedTime = 0
	retryBackoff := backoff.WithMaxRetries(backoff.WithContext(listBackoff, ctx), maxPublicationListAttempts-1)
	if err := backoff.Retry(list, retryBackoff); err != nil {
		return nil, err
	}
	return publications, nil
}

// listNodePublications returns the TridentVolumePublication CRs whose NodeID equals nodeName. It asks the API
// server to filter on the nodeID field; when the API server rejects that selector (a BadRequest), it lists every
// publication in pages and filters locally. A BadRequest with another cause reproduces on that unfiltered list and
// is returned from there. The strategy is fixed after the first list that decides it. Any other error is returned
// without changing the strategy.
func (c *Client) listNodePublications(
	ctx context.Context, nodeName string,
) ([]*tridentv1.TridentVolumePublication, error) {
	if c.publicationListStrategy.Load() != publicationListPaged {
		selector := fields.OneTermEqualSelector(publicationNodeIDField, nodeName).String()
		publications, err := c.listPublications(ctx, selector, nodeName)
		if err == nil {
			if c.publicationListStrategy.CompareAndSwap(publicationListUnresolved, publicationListSelector) {
				Logc(ctx).Info("Listing node volume publications with a server-side nodeID field selector.")
			}
			return publications, nil
		}
		if !apierrors.IsBadRequest(err) {
			return nil, err
		}
		if c.publicationListStrategy.Swap(publicationListPaged) != publicationListPaged {
			Logc(ctx).WithError(err).Info(
				"The API server rejected the nodeID field selector; listing all volume publications in pages.")
		}
	}
	return c.listPublications(ctx, "", nodeName)
}

// GetDesiredPublications returns the TridentVolumePublication CRs for the node
func (c *Client) GetDesiredPublications(
	ctx context.Context, nodeName string,
) (map[string]*models.VolumePublicationExternal, error) {
	if err := c.ensureTridentClient(); err != nil {
		return nil, err
	}
	publications, err := c.listNodePublications(ctx, nodeName)
	if err != nil {
		return nil, fmt.Errorf("list volume publications: %w", err)
	}

	desiredPublicationState := make(map[string]*models.VolumePublicationExternal)
	for _, pubCR := range publications {
		pub, pubErr := pubCR.Persistent()
		if pubErr != nil {
			return nil, pubErr
		}
		pubExternal := pub.ConstructExternal()
		desiredPublicationState[pubExternal.VolumeName] = pubExternal
	}
	return desiredPublicationState, nil
}

// GetNodeCleanupStatus reads publication cleanup state from the TridentNode CR.
func (c *Client) GetNodeCleanupStatus(ctx context.Context, nodeName string) (models.NodePublicationState, error) {
	if err := c.ensureTridentClient(); err != nil {
		return "", err
	}
	nodeCR, err := c.tridentClient.TridentV1().TridentNodes(c.tridentNamespace).Get(
		ctx, tridentv1.NameFix(nodeName), metav1.GetOptions{},
	)
	if err != nil {
		return "", err
	}
	nodeState := models.NodePublicationState(nodeCR.Status.PublicationState)
	if nodeState == "" {
		nodeState = models.NodePublicationState(nodeCR.PublicationState)
	}
	return nodeState, nil
}

// MarkNodeCleanupComplete sets ProvisionerReady on the TridentNode CR after local cleanup.
func (c *Client) MarkNodeCleanupComplete(ctx context.Context, nodeName string) error {
	if err := c.ensureTridentClient(); err != nil {
		return err
	}
	nodeCR, err := c.tridentClient.TridentV1().TridentNodes(c.tridentNamespace).Get(
		ctx, tridentv1.NameFix(nodeName), metav1.GetOptions{},
	)
	if err != nil {
		return err
	}
	nodeUpdate := nodeCR.DeepCopy()
	nodeUpdate.Spec.ProvisionerReady = convert.ToPtr(true)
	_, err = c.tridentClient.TridentV1().TridentNodes(c.tridentNamespace).Update(
		ctx, nodeUpdate, metav1.UpdateOptions{},
	)
	return err
}
