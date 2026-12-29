// Copyright 2026 NetApp, Inc. All Rights Reserved.

package ontap

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	nvmeEcoSimSVMName   = "svm1"
	nvmeEcoSimAggregate = "aggr1"
	// nvmeEcoSimHiddenReads is how many lookups by exact name miss a new namespace before it is reported.
	nvmeEcoSimHiddenReads = 1
	// nvmeEcoSimPageSize is small, so that lists use more than one page.
	nvmeEcoSimPageSize = 7
)

// ONTAP error codes, as documented in the ONTAP REST API reference
const (
	nvmeEcoSimVolumeNotFound       = "917927"
	nvmeEcoSimVolumeExists         = "917527"
	nvmeEcoSimNamespaceExists      = "72089725"
	nvmeEcoSimNamespaceMapped      = "72089796"
	nvmeEcoSimNamespaceNotFound    = "72090006"
	nvmeEcoSimCloneCreateProperty  = "72090012"
	nvmeEcoSimCloneOtherVolume     = "1260121"
	nvmeEcoSimCloneExists          = "1260136"
	nvmeEcoSimNamespaceSizeTooLow  = "72089723"
	nvmeEcoSimMapExists            = "72089790"
	nvmeEcoSimSubsystemExists      = "72090025"
	nvmeEcoSimSubsystemNotFound    = "72090001"
	nvmeEcoSimSubsystemHostExists  = "72089705"
	nvmeEcoSimEntryNotFound        = "4"
	nvmeEcoSimNamespaceMappedOther = "72089791"
)

// ============================================================================
// Simulated ONTAP REST server
// ============================================================================

// ontapSimRecord is a REST record in the form that it has as JSON.
type ontapSimRecord map[string]any

// nvmeEcoSimNamespace is a namespace held by nvmeEcoSimulator.
type nvmeEcoSimNamespace struct {
	uuid        string
	path        string
	size        int64
	blockSize   int64
	comment     string
	createTime  string
	hiddenReads int
	// data identifies the content. A clone has the data of its source.
	data string
}

// nvmeEcoSimVolume is a FlexVol held by nvmeEcoSimulator.
type nvmeEcoSimVolume struct {
	uuid       string
	size       int64
	info       ontapSimRecord
	namespaces map[string]*nvmeEcoSimNamespace
	snapshots  map[string]*nvmeEcoSimSnapshot
}

// nvmeEcoSimSnapshot is a snapshot of a FlexVol, with a copy of the namespaces that the FlexVol had at that time.
type nvmeEcoSimSnapshot struct {
	uuid       string
	createTime string
	namespaces map[string]nvmeEcoSimNamespace
}

// nvmeEcoSimGroup is a consistency group held by nvmeEcoSimulator.
type nvmeEcoSimGroup struct {
	uuid    string
	volumes []string
}

// nvmeEcoSimSubsystem is a subsystem held by nvmeEcoSimulator.
type nvmeEcoSimSubsystem struct {
	uuid    string
	comment string
	hosts   map[string]struct{}
}

// nvmeEcoSimulator is an HTTP server that imitates the ONTAP REST endpoints that the NVMe economy driver uses, so
// tests can run the driver together with the real REST client. It records every request that would lose data on a
// real system, and every request that it does not know.
type nvmeEcoSimulator struct {
	server  *httptest.Server
	svmUUID string

	m          sync.Mutex
	volumes    map[string]*nvmeEcoSimVolume
	subsystems map[string]*nvmeEcoSimSubsystem
	maps       map[string]string // namespace UUID to subsystem name
	groups     map[string]*nvmeEcoSimGroup
	jobs       map[string]ontapSimRecord
	destroyed  int
	violations []string

	// fail, if set, runs before each request and may return an HTTP status to answer with. It must be safe for
	// concurrent use, and tests change it only while no other goroutine is running.
	fail func(r *http.Request) int
	// rejectNamespace, if set, makes ONTAP refuse to create the namespaces for which it returns true.
	rejectNamespace func(name string) bool
}

func newNVMeEcoSimulator(t *testing.T) *nvmeEcoSimulator {
	t.Helper()

	s := &nvmeEcoSimulator{
		svmUUID:    uuid.NewString(),
		volumes:    make(map[string]*nvmeEcoSimVolume),
		subsystems: make(map[string]*nvmeEcoSimSubsystem),
		maps:       make(map[string]string),
		groups:     make(map[string]*nvmeEcoSimGroup),
		jobs:       make(map[string]ontapSimRecord),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/cluster", s.getCluster)
	mux.HandleFunc("GET /api/cluster/nodes", s.listNodes)
	mux.HandleFunc("GET /api/cluster/jobs/{uuid}", s.getJob)
	mux.HandleFunc("POST /api/support/ems/application-logs", s.createLog)
	mux.HandleFunc("GET /api/svm/svms", s.listSVMs)
	mux.HandleFunc("GET /api/svm/svms/{uuid}", s.getSVM)
	mux.HandleFunc("GET /api/network/ip/interfaces", s.listInterfaces)
	mux.HandleFunc("GET /api/storage/aggregates", s.listAggregates)
	mux.HandleFunc("GET /api/storage/luns", s.listLUNs)

	mux.HandleFunc("GET /api/storage/volumes", s.listVolumes)
	mux.HandleFunc("POST /api/storage/volumes", s.createVolume)
	mux.HandleFunc("PATCH /api/storage/volumes/{uuid}", s.modifyVolume)
	mux.HandleFunc("DELETE /api/storage/volumes/{uuid}", s.deleteVolume)

	mux.HandleFunc("GET /api/storage/volumes/{uuid}/snapshots", s.listSnapshots)
	mux.HandleFunc("DELETE /api/storage/volumes/{uuid}/snapshots/{snapshot}", s.deleteSnapshot)
	mux.HandleFunc("GET /api/application/consistency-groups", s.listGroups)
	mux.HandleFunc("POST /api/application/consistency-groups", s.createGroup)
	mux.HandleFunc("DELETE /api/application/consistency-groups/{uuid}", s.deleteGroup)
	mux.HandleFunc("POST /api/application/consistency-groups/{uuid}/snapshots", s.createGroupSnapshot)

	mux.HandleFunc("GET /api/storage/namespaces", s.listNamespaces)
	mux.HandleFunc("POST /api/storage/namespaces", s.createNamespace)
	mux.HandleFunc("PATCH /api/storage/namespaces/{uuid}", s.modifyNamespace)
	mux.HandleFunc("DELETE /api/storage/namespaces/{uuid}", s.deleteNamespace)

	mux.HandleFunc("GET /api/protocols/nvme/subsystems", s.listSubsystems)
	mux.HandleFunc("POST /api/protocols/nvme/subsystems", s.createSubsystem)
	mux.HandleFunc("DELETE /api/protocols/nvme/subsystems/{uuid}", s.deleteSubsystem)
	mux.HandleFunc("GET /api/protocols/nvme/subsystems/{uuid}/hosts", s.listHosts)
	mux.HandleFunc("POST /api/protocols/nvme/subsystems/{uuid}/hosts", s.addHost)
	mux.HandleFunc("DELETE /api/protocols/nvme/subsystems/{uuid}/hosts/{nqn}", s.removeHost)
	mux.HandleFunc("GET /api/protocols/nvme/subsystem-maps", s.listMaps)
	mux.HandleFunc("POST /api/protocols/nvme/subsystem-maps", s.createMap)
	mux.HandleFunc("DELETE /api/protocols/nvme/subsystem-maps/{subsystem}/{namespace}", s.deleteMap)

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.violation("unexpected request %s %s", r.Method, r.URL)
		writeOntapSimError(w, http.StatusNotFound, nvmeEcoSimEntryNotFound, "unknown endpoint")
	})

	s.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.fail != nil {
			if status := s.fail(r); status != 0 {
				writeOntapSimError(w, status, "1", "injected error")
				return
			}
		}
		// Give other requests a chance to run between two requests of the same call.
		time.Sleep(200 * time.Microsecond)

		s.m.Lock()
		defer s.m.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(s.server.Close)

	return s
}

// address returns the host and port of the server.
func (s *nvmeEcoSimulator) address() string {
	return s.server.Listener.Addr().String()
}

func (s *nvmeEcoSimulator) violation(format string, args ...any) {
	s.violations = append(s.violations, fmt.Sprintf(format, args...))
}

func writeOntapSim(w http.ResponseWriter, status int, body ontapSimRecord) {
	w.Header().Set("Content-Type", "application/hal+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeOntapSimError(w http.ResponseWriter, status int, code, message string) {
	writeOntapSim(w, status, ontapSimRecord{"error": ontapSimRecord{"code": code, "message": message}})
}

// matchesONTAPQuery reports whether value matches an ONTAP REST query, where * matches any characters, including
// slashes, and | separates alternatives.
func matchesONTAPQuery(query, value string) bool {
	for _, pattern := range strings.Split(query, "|") {
		parts := strings.Split(pattern, "*")
		if len(parts) == 1 {
			if pattern == value {
				return true
			}
			continue
		}
		rest, ok := strings.CutPrefix(value, parts[0])
		for _, part := range parts[1 : len(parts)-1] {
			if ok {
				_, rest, ok = strings.Cut(rest, part)
			}
		}
		if ok && strings.HasSuffix(rest, parts[len(parts)-1]) {
			return true
		}
	}
	return false
}

// values returns the values at a dotted path such as space.snapshot.reserve_percent.
func (r ontapSimRecord) values(path string) []string {
	key, rest, nested := strings.Cut(path, ".")
	value, ok := r[key]
	if !ok {
		return nil
	}
	switch value := value.(type) {
	case ontapSimRecord:
		if nested {
			return value.values(rest)
		}
	case []ontapSimRecord:
		var values []string
		for _, item := range value {
			values = append(values, item.values(rest)...)
		}
		return values
	default:
		if !nested {
			return []string{fmt.Sprint(value)}
		}
	}
	return nil
}

// selectFields returns the parts of the record that a request asked for. ONTAP always returns the name and UUID.
func (r ontapSimRecord) selectFields(fields []string, prefix string) ontapSimRecord {
	selected := make(ontapSimRecord)
	for key, value := range r {
		path := prefix + key
		wanted := key == "name" || key == "uuid"
		nested := false
		for _, field := range fields {
			wanted = wanted || field == "*" || field == "**" || field == path || strings.HasPrefix(path, field+".")
			nested = nested || strings.HasPrefix(field, path+".")
		}
		if wanted {
			selected[key] = value
		} else if nested {
			switch value := value.(type) {
			case ontapSimRecord:
				selected[key] = value.selectFields(fields, path+".")
			case []ontapSimRecord:
				items := make([]ontapSimRecord, 0, len(value))
				for _, item := range value {
					items = append(items, item.selectFields(fields, path+"."))
				}
				selected[key] = items
			}
		}
	}
	return selected
}

// writeCollection answers a collection GET with the records that match the query, one page at a time.
func (s *nvmeEcoSimulator) writeCollection(w http.ResponseWriter, r *http.Request, records []ontapSimRecord) {
	query := r.URL.Query()
	fields := strings.Split(query.Get("fields"), ",")
	start := query.Get("start.uuid")

	sort.Slice(records, func(i, j int) bool {
		return records[i].values("uuid")[0] < records[j].values("uuid")[0]
	})

	page := make([]ontapSimRecord, 0)
	links := ontapSimRecord{}
	for _, record := range records {
		recordUUID := record.values("uuid")[0]
		if recordUUID <= start || !s.matches(record, query) {
			continue
		}
		if len(page) == nvmeEcoSimPageSize {
			query.Set("start.uuid", page[len(page)-1]["uuid"].(string))
			links["next"] = ontapSimRecord{"href": r.URL.Path + "?" + query.Encode()}
			break
		}
		page = append(page, record.selectFields(fields, ""))
	}
	writeOntapSim(w, http.StatusOK, ontapSimRecord{"records": page, "num_records": len(page), "_links": links})
}

func (s *nvmeEcoSimulator) matches(record ontapSimRecord, query url.Values) bool {
	for key := range query {
		switch key {
		case "fields", "start.uuid", "return_records", "return_timeout", "max_records", "ignore_unknown_fields":
			continue
		}
		if key == "svm.uuid" {
			if query.Get(key) != s.svmUUID {
				return false
			}
			continue
		}
		matched := query.Get(key) == "*"
		for _, value := range record.values(key) {
			matched = matched || matchesONTAPQuery(query.Get(key), value)
		}
		if !matched {
			return false
		}
	}
	return true
}

// writeJob answers a request that ONTAP finishes in the background.
func (s *nvmeEcoSimulator) writeJob(w http.ResponseWriter, code int, message string) {
	jobUUID := uuid.NewString()
	job := ontapSimRecord{"uuid": jobUUID, "state": "success", "description": "simulated job"}
	if code != 0 {
		job["state"] = "failure"
		job["code"] = code
		job["message"] = message
	}
	s.jobs[jobUUID] = job
	writeOntapSim(w, http.StatusAccepted, ontapSimRecord{"job": ontapSimRecord{"uuid": jobUUID}})
}

// readOntapSimBody decodes a request body with nested objects as ontapSimRecord.
func readOntapSimBody[T any](r *http.Request) (body T, err error) {
	err = json.NewDecoder(r.Body).Decode(&body)
	return body, err
}

// ----------------------------------------------------------------------------
// Cluster and SVM
// ----------------------------------------------------------------------------

func (s *nvmeEcoSimulator) getCluster(w http.ResponseWriter, _ *http.Request) {
	writeOntapSim(w, http.StatusOK, ontapSimRecord{
		"name": "cluster1",
		"uuid": uuid.NewString(),
		"version": ontapSimRecord{
			"full": "NetApp Release 9.17.1", "generation": 9, "major": 17, "minor": 1,
		},
		"san_optimized": false,
		"disaggregated": false,
	})
}

func (s *nvmeEcoSimulator) listNodes(w http.ResponseWriter, r *http.Request) {
	s.writeCollection(w, r, []ontapSimRecord{
		{"name": "node1", "uuid": uuid.NewString(), "serial_number": "000000000001"},
	})
}

func (s *nvmeEcoSimulator) getJob(w http.ResponseWriter, r *http.Request) {
	job, ok := s.jobs[r.PathValue("uuid")]
	if !ok {
		writeOntapSimError(w, http.StatusNotFound, nvmeEcoSimEntryNotFound, "entry doesn't exist")
		return
	}
	writeOntapSim(w, http.StatusOK, job)
}

// createLog accepts the driver's heartbeat.
func (s *nvmeEcoSimulator) createLog(w http.ResponseWriter, _ *http.Request) {
	writeOntapSim(w, http.StatusCreated, ontapSimRecord{})
}

func (s *nvmeEcoSimulator) svm() ontapSimRecord {
	return ontapSimRecord{
		"name":       nvmeEcoSimSVMName,
		"uuid":       s.svmUUID,
		"state":      "running",
		"subtype":    "default",
		"aggregates": []ontapSimRecord{{"name": nvmeEcoSimAggregate, "uuid": uuid.NewString()}},
		"nvme":       ontapSimRecord{"allowed": true, "enabled": true},
	}
}

func (s *nvmeEcoSimulator) listSVMs(w http.ResponseWriter, r *http.Request) {
	s.writeCollection(w, r, []ontapSimRecord{s.svm()})
}

func (s *nvmeEcoSimulator) getSVM(w http.ResponseWriter, _ *http.Request) {
	writeOntapSim(w, http.StatusOK, s.svm())
}

func (s *nvmeEcoSimulator) listInterfaces(w http.ResponseWriter, r *http.Request) {
	s.writeCollection(w, r, []ontapSimRecord{
		{
			"name": "lif1", "uuid": uuid.NewString(), "state": "up", "services": "data_nvme_tcp",
			"ip": ontapSimRecord{"address": "192.0.2.10"},
		},
	})
}

func (s *nvmeEcoSimulator) listAggregates(w http.ResponseWriter, r *http.Request) {
	s.writeCollection(w, r, []ontapSimRecord{
		{
			"name": nvmeEcoSimAggregate, "uuid": uuid.NewString(),
			"block_storage": ontapSimRecord{"primary": ontapSimRecord{"disk_type": "ssd"}},
		},
	})
}

func (s *nvmeEcoSimulator) listLUNs(w http.ResponseWriter, r *http.Request) {
	s.writeCollection(w, r, nil)
}

// ----------------------------------------------------------------------------
// Volumes
// ----------------------------------------------------------------------------

func (v *nvmeEcoSimVolume) used() (used int64) {
	for _, namespace := range v.namespaces {
		used += namespace.size
	}
	return used
}

func (s *nvmeEcoSimulator) findVolume(volumeUUID string) (string, *nvmeEcoSimVolume) {
	for name, volume := range s.volumes {
		if volume.uuid == volumeUUID {
			return name, volume
		}
	}
	return "", nil
}

func (s *nvmeEcoSimulator) listVolumes(w http.ResponseWriter, r *http.Request) {
	records := make([]ontapSimRecord, 0, len(s.volumes))
	for _, volume := range s.volumes {
		record := make(ontapSimRecord)
		for key, value := range volume.info {
			record[key] = value
		}
		record["size"] = volume.size
		records = append(records, record)
	}
	s.writeCollection(w, r, records)
}

func (s *nvmeEcoSimulator) createVolume(w http.ResponseWriter, r *http.Request) {
	body, err := readOntapSimBody[struct {
		Name       string
		Size       int64
		Aggregates []struct{ Name string }
		Guarantee  struct{ Type string }
		Encryption struct{ Enabled bool }
		Tiering    struct{ Policy string }
		Space      struct {
			Snapshot struct {
				ReservePercent int64 `json:"reserve_percent"`
			}
		}
		SnapshotPolicy struct{ Name string } `json:"snapshot_policy"`
	}](r)
	if err != nil || body.Name == "" || len(body.Aggregates) != 1 || strings.Contains(body.Name, "-") {
		s.violation("invalid volume create %+v: %v", body, err)
		writeOntapSimError(w, http.StatusBadRequest, nvmeEcoSimEntryNotFound, "invalid volume")
		return
	}
	if s.volumes[body.Name] != nil {
		writeOntapSimError(w, http.StatusConflict, nvmeEcoSimVolumeExists, "volume already exists")
		return
	}

	volumeUUID := uuid.NewString()
	s.volumes[body.Name] = &nvmeEcoSimVolume{
		uuid:       volumeUUID,
		size:       body.Size,
		namespaces: make(map[string]*nvmeEcoSimNamespace),
		snapshots:  make(map[string]*nvmeEcoSimSnapshot),
		info: ontapSimRecord{
			"name":            body.Name,
			"uuid":            volumeUUID,
			"type":            "rw",
			"style":           "flexvol",
			"state":           "online",
			"aggregates":      []ontapSimRecord{{"name": body.Aggregates[0].Name, "uuid": uuid.NewString()}},
			"guarantee":       ontapSimRecord{"type": body.Guarantee.Type},
			"encryption":      ontapSimRecord{"enabled": body.Encryption.Enabled},
			"tiering":         ontapSimRecord{"policy": body.Tiering.Policy},
			"snapshot_policy": ontapSimRecord{"name": body.SnapshotPolicy.Name},
			"space": ontapSimRecord{
				"snapshot": ontapSimRecord{"reserve_percent": body.Space.Snapshot.ReservePercent, "used": 0},
			},
			"nas": ontapSimRecord{"export_policy": ontapSimRecord{"name": "default"}, "unix_permissions": 755},
		},
	}
	s.writeJob(w, 0, "")
}

func (s *nvmeEcoSimulator) modifyVolume(w http.ResponseWriter, r *http.Request) {
	name, volume := s.findVolume(r.PathValue("uuid"))
	if volume == nil {
		writeOntapSimError(w, http.StatusNotFound, nvmeEcoSimVolumeNotFound, "volume not found")
		return
	}
	body, err := readOntapSimBody[map[string]any](r)
	if err != nil {
		writeOntapSimError(w, http.StatusBadRequest, nvmeEcoSimEntryNotFound, err.Error())
		return
	}
	for key, value := range body {
		if key != "size" {
			s.violation("unexpected change of %s on volume %s", key, name)
			continue
		}
		volume.size = int64(value.(float64))
		if used := volume.used(); volume.size < used {
			s.violation("FlexVol %s set to %d bytes while its namespaces need %d", name, volume.size, used)
		}
	}
	s.writeJob(w, 0, "")
}

func (s *nvmeEcoSimulator) deleteVolume(w http.ResponseWriter, r *http.Request) {
	name, volume := s.findVolume(r.PathValue("uuid"))
	if volume == nil {
		writeOntapSimError(w, http.StatusNotFound, nvmeEcoSimVolumeNotFound, "volume not found")
		return
	}
	for namespace := range volume.namespaces {
		s.violation("FlexVol %s destroyed while it held %s", name, namespace)
	}
	delete(s.volumes, name)
	s.destroyed++
	s.writeJob(w, 0, "")
}

// ----------------------------------------------------------------------------
// Volume snapshots and consistency groups
// ----------------------------------------------------------------------------

func (s *nvmeEcoSimulator) listSnapshots(w http.ResponseWriter, r *http.Request) {
	_, volume := s.findVolume(r.PathValue("uuid"))
	if volume == nil {
		writeOntapSimError(w, http.StatusNotFound, nvmeEcoSimVolumeNotFound, "volume not found")
		return
	}
	records := make([]ontapSimRecord, 0, len(volume.snapshots))
	for name, snapshot := range volume.snapshots {
		records = append(records, ontapSimRecord{
			"name": name, "uuid": snapshot.uuid, "create_time": snapshot.createTime,
		})
	}
	s.writeCollection(w, r, records)
}

func (s *nvmeEcoSimulator) deleteSnapshot(w http.ResponseWriter, r *http.Request) {
	_, volume := s.findVolume(r.PathValue("uuid"))
	if volume != nil {
		for name, snapshot := range volume.snapshots {
			if snapshot.uuid == r.PathValue("snapshot") {
				delete(volume.snapshots, name)
				s.writeJob(w, 0, "")
				return
			}
		}
	}
	writeOntapSimError(w, http.StatusNotFound, nvmeEcoSimEntryNotFound, "entry doesn't exist")
}

func (s *nvmeEcoSimulator) listGroups(w http.ResponseWriter, r *http.Request) {
	records := make([]ontapSimRecord, 0, len(s.groups))
	for name, group := range s.groups {
		records = append(records, ontapSimRecord{"name": name, "uuid": group.uuid})
	}
	s.writeCollection(w, r, records)
}

func (s *nvmeEcoSimulator) createGroup(w http.ResponseWriter, r *http.Request) {
	body, err := readOntapSimBody[struct {
		Name    string
		Volumes []struct{ Name string }
	}](r)
	if err != nil {
		writeOntapSimError(w, http.StatusBadRequest, nvmeEcoSimEntryNotFound, err.Error())
		return
	}
	group := &nvmeEcoSimGroup{uuid: uuid.NewString()}
	for _, volume := range body.Volumes {
		if s.volumes[volume.Name] == nil {
			writeOntapSimError(w, http.StatusNotFound, nvmeEcoSimVolumeNotFound, "volume not found")
			return
		}
		group.volumes = append(group.volumes, volume.Name)
	}
	s.groups[body.Name] = group
	s.writeJob(w, 0, "")
}

func (s *nvmeEcoSimulator) deleteGroup(w http.ResponseWriter, r *http.Request) {
	for name, group := range s.groups {
		if group.uuid == r.PathValue("uuid") {
			delete(s.groups, name)
			s.writeJob(w, 0, "")
			return
		}
	}
	writeOntapSimError(w, http.StatusNotFound, nvmeEcoSimEntryNotFound, "entry doesn't exist")
}

func (s *nvmeEcoSimulator) createGroupSnapshot(w http.ResponseWriter, r *http.Request) {
	body, err := readOntapSimBody[struct{ Name string }](r)
	if err != nil {
		writeOntapSimError(w, http.StatusBadRequest, nvmeEcoSimEntryNotFound, err.Error())
		return
	}
	for _, group := range s.groups {
		if group.uuid != r.PathValue("uuid") {
			continue
		}
		createTime := time.Now().UTC().Format(time.RFC3339)
		for _, name := range group.volumes {
			volume := s.volumes[name]
			snapshot := &nvmeEcoSimSnapshot{
				uuid: uuid.NewString(), createTime: createTime, namespaces: make(map[string]nvmeEcoSimNamespace),
			}
			for namespaceName, namespace := range volume.namespaces {
				snapshot.namespaces[namespaceName] = *namespace
			}
			volume.snapshots[body.Name] = snapshot
		}
		s.writeJob(w, 0, "")
		return
	}
	writeOntapSimError(w, http.StatusNotFound, nvmeEcoSimEntryNotFound, "entry doesn't exist")
}

// ----------------------------------------------------------------------------
// Namespaces
// ----------------------------------------------------------------------------

// splitNamespacePath returns the FlexVol and namespace names in /vol/<flexvol>/<namespace>.
func splitNamespacePath(path string) (flexvol, namespace string) {
	elements := strings.Split(path, "/")
	if len(elements) != 4 {
		return "", ""
	}
	return elements[2], elements[3]
}

func (s *nvmeEcoSimulator) findNamespace(namespaceUUID string) (*nvmeEcoSimVolume, *nvmeEcoSimNamespace) {
	for _, volume := range s.volumes {
		for _, namespace := range volume.namespaces {
			if namespace.uuid == namespaceUUID {
				return volume, namespace
			}
		}
	}
	return nil, nil
}

func (s *nvmeEcoSimulator) namespaceByPath(path string) (*nvmeEcoSimVolume, *nvmeEcoSimNamespace) {
	flexvol, name := splitNamespacePath(path)
	volume := s.volumes[flexvol]
	if volume == nil {
		return nil, nil
	}
	return volume, volume.namespaces[name]
}

func (n *nvmeEcoSimNamespace) record() ontapSimRecord {
	flexvol, name := splitNamespacePath(n.path)
	return ontapSimRecord{
		"name":        n.path,
		"uuid":        n.uuid,
		"os_type":     "linux",
		"comment":     n.comment,
		"create_time": n.createTime,
		"space":       ontapSimRecord{"size": n.size, "block_size": n.blockSize, "used": 0},
		"status":      ontapSimRecord{"state": "online", "read_only": false},
		"location":    ontapSimRecord{"namespace": name, "volume": ontapSimRecord{"name": flexvol}},
	}
}

func (s *nvmeEcoSimulator) listNamespaces(w http.ResponseWriter, r *http.Request) {
	records := make([]ontapSimRecord, 0)
	for _, volume := range s.volumes {
		for _, namespace := range volume.namespaces {
			if namespace.hiddenReads > 0 && namespace.path == r.URL.Query().Get("name") {
				namespace.hiddenReads--
				continue
			}
			records = append(records, namespace.record())
		}
	}
	s.writeCollection(w, r, records)
}

// nvmeEcoSimNamespaceBody is the body of a namespace POST or PATCH.
type nvmeEcoSimNamespaceBody struct {
	Name    string
	OSType  string `json:"os_type"`
	Comment *string
	Space   *struct {
		Size      int64
		BlockSize int64 `json:"block_size"`
	}
	Clone *struct {
		Source struct{ Name, UUID string }
	}
	QosPolicy any `json:"qos_policy"`
}

// cloneSource returns the FlexVol and the namespace that a clone request copies.
func (s *nvmeEcoSimulator) cloneSource(body nvmeEcoSimNamespaceBody) (*nvmeEcoSimVolume, *nvmeEcoSimNamespace) {
	if body.Clone.Source.UUID != "" {
		return s.findNamespace(body.Clone.Source.UUID)
	}
	// A source may be in a snapshot of the FlexVol, at /vol/<flexvol>/.snapshot/<snapshot>/<namespace>.
	elements := strings.Split(body.Clone.Source.Name, "/")
	if len(elements) == 6 && elements[3] == ".snapshot" && s.volumes[elements[2]] != nil {
		volume := s.volumes[elements[2]]
		if snapshot := volume.snapshots[elements[4]]; snapshot != nil {
			if namespace, ok := snapshot.namespaces[elements[5]]; ok {
				return volume, &namespace
			}
		}
		return nil, nil
	}
	return s.namespaceByPath(body.Clone.Source.Name)
}

func (s *nvmeEcoSimulator) createNamespace(w http.ResponseWriter, r *http.Request) {
	body, err := readOntapSimBody[nvmeEcoSimNamespaceBody](r)
	if err != nil {
		writeOntapSimError(w, http.StatusBadRequest, nvmeEcoSimEntryNotFound, err.Error())
		return
	}
	if body.QosPolicy != nil {
		s.violation("QoS policy set on namespace %s", body.Name)
	}
	flexvol, name := splitNamespacePath(body.Name)
	volume := s.volumes[flexvol]
	if volume == nil {
		writeOntapSimError(w, http.StatusNotFound, nvmeEcoSimVolumeNotFound, "volume not found")
		return
	}

	if s.rejectNamespace != nil && s.rejectNamespace(name) {
		writeOntapSimError(w, http.StatusInternalServerError, "1", "injected error")
		return
	}

	namespace := &nvmeEcoSimNamespace{
		uuid:        uuid.NewString(),
		path:        body.Name,
		createTime:  time.Now().UTC().Format(time.RFC3339),
		hiddenReads: nvmeEcoSimHiddenReads,
	}
	if body.Comment != nil {
		namespace.comment = *body.Comment
	}

	if body.Clone != nil {
		if body.OSType != "" || body.Space != nil {
			writeOntapSimError(w, http.StatusBadRequest, nvmeEcoSimCloneCreateProperty,
				"the property cannot be specified when creating an NVMe namespace clone")
			return
		}
		sourceVolume, source := s.cloneSource(body)
		if source == nil {
			writeOntapSimError(w, http.StatusBadRequest, nvmeEcoSimNamespaceNotFound, "the clone source was not found")
			return
		}
		if sourceVolume != volume {
			writeOntapSimError(w, http.StatusBadRequest, nvmeEcoSimCloneOtherVolume,
				"cloning a namespace to a different volume is not supported")
			return
		}
		if volume.namespaces[name] != nil {
			writeOntapSimError(w, http.StatusConflict, nvmeEcoSimCloneExists,
				"the destination for a clone operation already exists")
			return
		}
		namespace.size = source.size
		namespace.blockSize = source.blockSize
		namespace.data = source.data
	} else {
		if body.OSType == "" || body.Space == nil || body.Space.Size <= 0 {
			writeOntapSimError(w, http.StatusBadRequest, nvmeEcoSimNamespaceSizeTooLow, "invalid namespace")
			return
		}
		if volume.namespaces[name] != nil {
			writeOntapSimError(w, http.StatusConflict, nvmeEcoSimNamespaceExists,
				"a LUN or NVMe namespace already exists at the specified path")
			return
		}
		namespace.size = body.Space.Size
		namespace.blockSize = body.Space.BlockSize
		namespace.data = namespace.uuid
	}

	volume.namespaces[name] = namespace
	writeOntapSim(w, http.StatusCreated, ontapSimRecord{
		"records": []ontapSimRecord{namespace.record()}, "num_records": 1,
	})
}

func (s *nvmeEcoSimulator) modifyNamespace(w http.ResponseWriter, r *http.Request) {
	volume, namespace := s.findNamespace(r.PathValue("uuid"))
	if namespace == nil {
		writeOntapSimError(w, http.StatusNotFound, nvmeEcoSimNamespaceNotFound, "the namespace was not found")
		return
	}
	body, err := readOntapSimBody[nvmeEcoSimNamespaceBody](r)
	if err != nil {
		writeOntapSimError(w, http.StatusBadRequest, nvmeEcoSimEntryNotFound, err.Error())
		return
	}

	if body.Clone != nil {
		// The data is overwritten in place. The UUID and the subsystem map stay, the size follows the source.
		sourceVolume, source := s.cloneSource(body)
		if source == nil || sourceVolume != volume {
			writeOntapSimError(w, http.StatusBadRequest, nvmeEcoSimNamespaceNotFound, "the clone source was not found")
			return
		}
		namespace.data = source.data
		namespace.size = source.size
		namespace.comment = ""
	}
	if body.Space != nil {
		if body.Space.Size < namespace.size {
			s.violation("namespace %s shrunk from %d to %d bytes", namespace.path, namespace.size, body.Space.Size)
		}
		namespace.size = body.Space.Size
		if used := volume.used(); volume.size < used {
			s.violation("FlexVol of %s has %d bytes while its namespaces need %d", namespace.path, volume.size, used)
		}
	}
	if body.Comment != nil {
		namespace.comment = *body.Comment
	}
	writeOntapSim(w, http.StatusOK, ontapSimRecord{})
}

func (s *nvmeEcoSimulator) deleteNamespace(w http.ResponseWriter, r *http.Request) {
	volume, namespace := s.findNamespace(r.PathValue("uuid"))
	if namespace == nil {
		writeOntapSimError(w, http.StatusNotFound, nvmeEcoSimNamespaceNotFound, "the namespace was not found")
		return
	}
	if _, mapped := s.maps[namespace.uuid]; mapped {
		writeOntapSimError(w, http.StatusConflict, nvmeEcoSimNamespaceMapped,
			"the namespace must be unmapped before deletion")
		return
	}
	_, name := splitNamespacePath(namespace.path)
	delete(volume.namespaces, name)
	writeOntapSim(w, http.StatusOK, ontapSimRecord{})
}

// ----------------------------------------------------------------------------
// Subsystems
// ----------------------------------------------------------------------------

func (s *nvmeEcoSimulator) findSubsystem(subsystemUUID string) (string, *nvmeEcoSimSubsystem) {
	for name, subsystem := range s.subsystems {
		if subsystem.uuid == subsystemUUID {
			return name, subsystem
		}
	}
	return "", nil
}

func (s *nvmeEcoSimulator) subsystemRecord(name string) ontapSimRecord {
	subsystem := s.subsystems[name]
	return ontapSimRecord{
		"name":       name,
		"uuid":       subsystem.uuid,
		"os_type":    "linux",
		"comment":    subsystem.comment,
		"target_nqn": "nqn.1992-08.com.netapp:sn.1:subsystem." + name,
	}
}

func (s *nvmeEcoSimulator) listSubsystems(w http.ResponseWriter, r *http.Request) {
	records := make([]ontapSimRecord, 0, len(s.subsystems))
	for name := range s.subsystems {
		records = append(records, s.subsystemRecord(name))
	}
	s.writeCollection(w, r, records)
}

func (s *nvmeEcoSimulator) createSubsystem(w http.ResponseWriter, r *http.Request) {
	body, err := readOntapSimBody[struct{ Name, Comment string }](r)
	if err != nil {
		writeOntapSimError(w, http.StatusBadRequest, nvmeEcoSimEntryNotFound, err.Error())
		return
	}
	if s.subsystems[body.Name] != nil {
		writeOntapSimError(w, http.StatusConflict, nvmeEcoSimSubsystemExists, "the NVMe subsystem already exists")
		return
	}
	s.subsystems[body.Name] = &nvmeEcoSimSubsystem{
		uuid: uuid.NewString(), comment: body.Comment, hosts: make(map[string]struct{}),
	}
	writeOntapSim(w, http.StatusCreated, ontapSimRecord{
		"records": []ontapSimRecord{s.subsystemRecord(body.Name)}, "num_records": 1,
	})
}

func (s *nvmeEcoSimulator) deleteSubsystem(w http.ResponseWriter, r *http.Request) {
	name, subsystem := s.findSubsystem(r.PathValue("uuid"))
	if subsystem == nil {
		writeOntapSimError(w, http.StatusNotFound, nvmeEcoSimSubsystemNotFound, "the NVMe subsystem does not exist")
		return
	}
	for namespaceUUID, mapped := range s.maps {
		if mapped == name {
			s.violation("subsystem %s deleted while namespace %s was mapped to it", name, namespaceUUID)
			delete(s.maps, namespaceUUID)
		}
	}
	delete(s.subsystems, name)
	writeOntapSim(w, http.StatusOK, ontapSimRecord{})
}

func (s *nvmeEcoSimulator) listHosts(w http.ResponseWriter, r *http.Request) {
	_, subsystem := s.findSubsystem(r.PathValue("uuid"))
	if subsystem == nil {
		writeOntapSimError(w, http.StatusNotFound, nvmeEcoSimSubsystemNotFound, "the NVMe subsystem does not exist")
		return
	}
	records := make([]ontapSimRecord, 0, len(subsystem.hosts))
	for nqn := range subsystem.hosts {
		records = append(records, ontapSimRecord{"nqn": nqn})
	}
	writeOntapSim(w, http.StatusOK, ontapSimRecord{"records": records, "num_records": len(records)})
}

func (s *nvmeEcoSimulator) addHost(w http.ResponseWriter, r *http.Request) {
	_, subsystem := s.findSubsystem(r.PathValue("uuid"))
	if subsystem == nil {
		writeOntapSimError(w, http.StatusNotFound, nvmeEcoSimSubsystemNotFound, "the NVMe subsystem does not exist")
		return
	}
	body, err := readOntapSimBody[struct{ NQN string }](r)
	if err != nil {
		writeOntapSimError(w, http.StatusBadRequest, nvmeEcoSimEntryNotFound, err.Error())
		return
	}
	if _, ok := subsystem.hosts[body.NQN]; ok {
		writeOntapSimError(w, http.StatusConflict, nvmeEcoSimSubsystemHostExists, "the host already exists")
		return
	}
	subsystem.hosts[body.NQN] = struct{}{}
	writeOntapSim(w, http.StatusCreated, ontapSimRecord{})
}

func (s *nvmeEcoSimulator) removeHost(w http.ResponseWriter, r *http.Request) {
	_, subsystem := s.findSubsystem(r.PathValue("uuid"))
	if subsystem == nil {
		writeOntapSimError(w, http.StatusNotFound, nvmeEcoSimSubsystemNotFound, "the NVMe subsystem does not exist")
		return
	}
	delete(subsystem.hosts, r.PathValue("nqn"))
	writeOntapSim(w, http.StatusOK, ontapSimRecord{})
}

func (s *nvmeEcoSimulator) listMaps(w http.ResponseWriter, r *http.Request) {
	// A map is identified by its namespace and subsystem, so ONTAP returns both without being asked. The REST client
	// reads only one page of maps, because a subsystem cannot hold more namespaces than fit in one.
	records := make([]ontapSimRecord, 0, len(s.maps))
	for namespaceUUID, name := range s.maps {
		record := ontapSimRecord{
			"namespace": ontapSimRecord{"uuid": namespaceUUID},
			"subsystem": ontapSimRecord{"uuid": s.subsystems[name].uuid, "name": name},
		}
		if s.matches(record, r.URL.Query()) {
			records = append(records, record)
		}
	}
	writeOntapSim(w, http.StatusOK, ontapSimRecord{"records": records, "num_records": len(records)})
}

func (s *nvmeEcoSimulator) createMap(w http.ResponseWriter, r *http.Request) {
	body, err := readOntapSimBody[struct {
		Namespace struct{ UUID string }
		Subsystem struct{ UUID string }
	}](r)
	if err != nil {
		writeOntapSimError(w, http.StatusBadRequest, nvmeEcoSimEntryNotFound, err.Error())
		return
	}
	name, subsystem := s.findSubsystem(body.Subsystem.UUID)
	if subsystem == nil {
		writeOntapSimError(w, http.StatusBadRequest, nvmeEcoSimSubsystemNotFound, "the NVMe subsystem was not found")
		return
	}
	if _, namespace := s.findNamespace(body.Namespace.UUID); namespace == nil {
		writeOntapSimError(w, http.StatusBadRequest, nvmeEcoSimNamespaceNotFound, "the namespace was not found")
		return
	}
	if mapped, ok := s.maps[body.Namespace.UUID]; ok {
		code := nvmeEcoSimMapExists
		if mapped != name {
			code = nvmeEcoSimNamespaceMappedOther
		}
		writeOntapSimError(w, http.StatusConflict, code, "the namespace is already mapped to subsystem "+mapped)
		return
	}
	s.maps[body.Namespace.UUID] = name
	writeOntapSim(w, http.StatusCreated, ontapSimRecord{})
}

func (s *nvmeEcoSimulator) deleteMap(w http.ResponseWriter, r *http.Request) {
	name, _ := s.findSubsystem(r.PathValue("subsystem"))
	namespaceUUID := r.PathValue("namespace")
	if mapped, ok := s.maps[namespaceUUID]; !ok || mapped != name {
		writeOntapSimError(w, http.StatusNotFound, nvmeEcoSimEntryNotFound, "entry doesn't exist")
		return
	}
	delete(s.maps, namespaceUUID)
	writeOntapSim(w, http.StatusOK, ontapSimRecord{})
}

// ----------------------------------------------------------------------------
// Checks
// ----------------------------------------------------------------------------

// find returns copies of the namespaces with the given name in any FlexVol.
func (s *nvmeEcoSimulator) find(name string) (found []nvmeEcoSimNamespace) {
	s.m.Lock()
	defer s.m.Unlock()

	for _, volume := range s.volumes {
		if namespace := volume.namespaces[name]; namespace != nil {
			found = append(found, *namespace)
		}
	}
	return found
}

// write changes the data of a namespace, like a host does, and returns the data that it had before.
func (s *nvmeEcoSimulator) write(t *testing.T, name string) (before string) {
	t.Helper()

	s.m.Lock()
	defer s.m.Unlock()

	for _, volume := range s.volumes {
		if namespace := volume.namespaces[name]; namespace != nil {
			before = namespace.data
			namespace.data = uuid.NewString()
			return before
		}
	}
	require.FailNow(t, "Namespace not found", name)
	return ""
}

// hasAccess reports whether a host can reach a namespace through the subsystem that the namespace is mapped to.
func (s *nvmeEcoSimulator) hasAccess(hostNQN, namespaceUUID string) bool {
	s.m.Lock()
	defer s.m.Unlock()

	subsystem := s.subsystems[s.maps[namespaceUUID]]
	if subsystem == nil {
		return false
	}
	_, ok := subsystem.hosts[hostNQN]
	return ok
}

// assertConsistent checks that no request lost data and that no FlexVol was left empty or undersized.
func (s *nvmeEcoSimulator) assertConsistent(t *testing.T) {
	t.Helper()

	s.m.Lock()
	defer s.m.Unlock()

	assert.Empty(t, s.violations, "The driver should not lose data or send unexpected requests")
	for name, volume := range s.volumes {
		assert.NotEmpty(t, volume.namespaces, "FlexVol %s should not be left empty", name)
		assert.GreaterOrEqual(t, volume.size, volume.used(), "FlexVol %s should fit its namespaces", name)
	}
}

// sizeString formats a size the way a volume config holds it.
func sizeString(size int64) string {
	return strconv.FormatInt(size, 10)
}
