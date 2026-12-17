package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	bolt "go.etcd.io/bbolt"
	"goim/internal/domain"
)

type pending struct {
	Sequence      uint64
	PeerID        string
	Envelope      envelope
	WireTransport string `json:",omitempty"`
	WirePeerID    string `json:",omitempty"`
	QueuedOffline bool   `json:",omitempty"`
}
type ownershipOffer struct {
	PeerID    string
	GroupID   string
	Stage     string
	CreatedAt time.Time
}
type persisted struct {
	AutomationNext          int                          `json:",omitempty"`
	AutomationSequences     map[string]int               `json:",omitempty"`
	AutomationReplies       map[string]string            `json:",omitempty"`
	PartialCleanup          map[string]bool              // a missing journal identifies stores predating automatic cleanup
	ReceiveScratch          map[string]receiveScratch    `json:",omitempty"`
	ContactVisibility       map[string]contactVisibility `json:",omitempty"`
	ManualContactGroups     map[string]bool              `json:",omitempty"`
	PeerRemarks             map[string]string            `json:",omitempty"`
	MessageTargets          map[string][]string
	MessageRecalls          map[string]bool
	MemberProjects          map[string]memberCatalog `json:",omitempty"`
	CatalogRevisions        map[string]uint64
	PrinterCatalogRevisions map[string]uint64
	PrintCredentials        map[string]credential    `json:",omitempty"`
	PrintGrants             map[string]printerGrant  `json:",omitempty"`
	PrintAccess             map[string]printerAccess `json:",omitempty"`
	NextSequence            uint64
	TransferTombstones      map[string]string
	ReceivePublications     map[string]receivePublication `json:",omitempty"`
	PeerBridges             map[string]peerBridge
	CompatDiscoveryPorts    map[string]uint16 `json:",omitempty"`
	NativeGroups            map[string]nativeGroup
	NativeGroupInvites      map[string]nativeGroupInvite `json:",omitempty"`
	Version                 int
	State                   domain.State
	Outbox                  map[string]pending
	Seen                    map[string]bool
	OwnerOffers             map[string]ownershipOffer
	BrowserShares           map[string]browserShare
	BrowserPort             string
	WebAutoUntil            time.Time `json:",omitzero"`
	BrowserHomeToken        string
	LockCredential          credential
}

func openStore(dir string) (*bolt.DB, persisted, error) {
	var data persisted
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, data, err
	}
	db, err := bolt.Open(filepath.Join(dir, "goim.db"), 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, data, fmt.Errorf("打开本地数据库（可能已有实例使用此目录）: %w", err)
	}
	err = db.Update(func(tx *bolt.Tx) error {
		b, e := tx.CreateBucketIfNotExists([]byte("app"))
		if e != nil {
			return e
		}
		v := b.Get([]byte("state"))
		if len(v) > 0 {
			return json.Unmarshal(v, &data)
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, data, err
	}
	if data.Version > 1 {
		db.Close()
		return nil, data, fmt.Errorf("数据库版本 %d 高于当前应用支持版本", data.Version)
	}
	data.Version = 1
	if data.MessageTargets == nil {
		data.MessageTargets = make(map[string][]string)
	}
	if data.MessageRecalls == nil {
		data.MessageRecalls = make(map[string]bool)
	}
	if data.CatalogRevisions == nil {
		data.CatalogRevisions = make(map[string]uint64)
	}
	if data.PrinterCatalogRevisions == nil {
		data.PrinterCatalogRevisions = make(map[string]uint64)
	}
	if data.TransferTombstones == nil {
		data.TransferTombstones = make(map[string]string)
	}
	if data.PeerBridges == nil {
		data.PeerBridges = make(map[string]peerBridge)
	}
	if data.NativeGroupInvites == nil {
		data.NativeGroupInvites = make(map[string]nativeGroupInvite)
	}
	for i := range data.State.Groups {
		g := &data.State.Groups[i]
		if data.NativeGroups[g.ID].WireID != "" {
			g.Transport = transportNWT
		}
	}
	if data.OwnerOffers == nil {
		data.OwnerOffers = make(map[string]ownershipOffer)
	}
	if data.Outbox == nil {
		data.Outbox = make(map[string]pending)
	}
	if data.Seen == nil {
		data.Seen = make(map[string]bool)
	}
	initManualContactGroups(&data)
	if migrateLegacyShareIndexes(db, &data) {
		_ = saveStore(db, &data)
	}
	return db, data, nil
}

func saveStore(db *bolt.DB, p *persisted) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return db.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte("app")).Put([]byte("state"), data) })
}
