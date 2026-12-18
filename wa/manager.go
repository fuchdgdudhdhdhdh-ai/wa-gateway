package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"go.mau.fi/libsignal/ecc"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

type deviceOwner struct {
	TelegramID int64
	DeviceID   string
	Phone      string
	PushName   string
}

type Manager struct {
	container *sqlstore.Container
	ownerDB   *sql.DB
	mu sync.RWMutex
	clients map[int64]*whatsmeow.Client
	devices map[int64]*store.Device
	registered map[int64]bool
	opMu sync.Mutex
	userLocks map[int64]*sync.Mutex
	callback string
	secret string
	http *http.Client
	ctx context.Context
}

func NewManager(ctx context.Context, databaseURL, callback, secret string) (*Manager, error) {
	if token := os.Getenv("WA_ATTESTATION_TOKEN"); token != "" {
		whatsmeow.AttestationToken = token
	}
	ownerDB, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return nil, fmt.Errorf("open device owner database: %w", err)
	}
	if err = ownerDB.PingContext(ctx); err != nil {
		_ = ownerDB.Close()
		return nil, fmt.Errorf("connect device owner database: %w", err)
	}
	_, err = ownerDB.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS wa_gateway_device_owners (
		telegram_id BIGINT PRIMARY KEY,
		device_id TEXT NOT NULL UNIQUE,
		phone TEXT NOT NULL,
		push_name TEXT NOT NULL DEFAULT 'User',
		updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
	)`)
	if err != nil {
		_ = ownerDB.Close()
		return nil, fmt.Errorf("initialize device owner mapping: %w", err)
	}

	container, err := sqlstore.New(ctx, "pgx", databaseURL, nil)
	if err != nil {
		_ = ownerDB.Close()
		return nil, fmt.Errorf("open whatsmeow store: %w", err)
	}
	m := &Manager{
		container: container, ownerDB: ownerDB,
		clients: map[int64]*whatsmeow.Client{}, devices: map[int64]*store.Device{},
		registered: map[int64]bool{},
		userLocks: map[int64]*sync.Mutex{}, callback: callback, secret: secret,
		http: &http.Client{Timeout: 10 * time.Second}, ctx: ctx,
	}
	devices, err := container.GetAllDevices(ctx)
	if err != nil {
		_ = container.Close()
		_ = ownerDB.Close()
		return nil, fmt.Errorf("load saved devices: %w", err)
	}
	for _, device := range devices {
		if device == nil || device.ID == nil {
			log.Printf("skip WhatsApp device without a JID during restore")
			continue
		}
		deviceID := device.ID.String()
		var restored struct {
			TelegramID int64  `json:"telegram_id"`
			Phone      string `json:"phone"`
			PushName   string `json:"push_name"`
		}
		restoreErr := m.callbackJSONRetry(ctx, "/internal/status", map[string]any{
			"event": "restore", "device_id": deviceID,
		}, &restored)
		if restoreErr != nil {
			log.Printf("restore Telegram owner for WhatsApp device %s: %v", deviceID, restoreErr)
		}
		if restored.TelegramID == 0 {
			owner, ownerErr := m.deviceOwnerByID(ctx, deviceID)
			if ownerErr != nil {
				log.Printf("load durable owner for WhatsApp device %s: %v", deviceID, ownerErr)
				continue
			}
			if owner == nil {
				continue
			}
			restored.TelegramID = owner.TelegramID
			syncCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			syncErr := m.callbackJSONRetry(syncCtx, "/internal/status", map[string]any{
				"event": "registered", "telegram_id": owner.TelegramID,
				"status": "registered", "device_id": owner.DeviceID,
				"phone": owner.Phone, "push_name": owner.PushName,
			}, nil)
			cancel()
			if syncErr != nil {
				log.Printf("repair Python account row for Telegram user %d: %v", owner.TelegramID, syncErr)
			}
		}
		if restored.TelegramID <= 0 {
			continue
		}
		if restored.Phone != "" {
			if restored.PushName == "" {
				restored.PushName = "User"
			}
			if err := m.saveDeviceOwner(ctx, restored.TelegramID, deviceID, restored.Phone, restored.PushName); err != nil {
				log.Printf("backfill durable owner for Telegram user %d: %v", restored.TelegramID, err)
			}
		}
		client := m.newClient(device, restored.TelegramID)
		m.mu.Lock()
		m.clients[restored.TelegramID] = client
		m.devices[restored.TelegramID] = device
		m.registered[restored.TelegramID] = true
		m.mu.Unlock()
		if connectErr := client.Connect(); connectErr != nil {
			_ = m.callbackJSON(ctx, "/internal/status", map[string]any{
				"telegram_id": restored.TelegramID, "status": "disconnected", "error": connectErr.Error(),
			}, nil)
		}
	}
	return m, nil
}

func (m *Manager) newClient(device *store.Device, telegramID int64) *whatsmeow.Client {
	client:=whatsmeow.NewClient(device,nil)
	client.EnableAutoReconnect=true
	client.AddEventHandler(func(evt any) {
		switch e:=evt.(type) {
		case *events.LinkCodeRequest:
			_ = m.callbackJSON(m.ctx,"/internal/link-request",map[string]any{"telegram_id":telegramID,"platform":e.Platform},nil)
		case *events.LinkCodeSuccess:
			_ = m.callbackJSON(m.ctx,"/internal/link-success",map[string]any{"telegram_id":telegramID},nil)
		case *events.Connected:
			deviceID:=""; if device.ID!=nil { deviceID=device.ID.String() }
			_ = m.callbackJSON(m.ctx,"/internal/status",map[string]any{"telegram_id":telegramID,"status":"connected","device_id":deviceID},nil)
		case *events.LoggedOut:
			client.ClearPendingLink()
			if err := m.deleteDeviceOwner(m.ctx, telegramID); err != nil {
				log.Printf("delete durable WhatsApp owner for Telegram user %d: %v", telegramID, err)
			}
			// Protect Device.ID and the manager maps together: Status reads the
			// durable device identifier while holding this same mutex.
			m.mu.Lock()
			if device != nil {
				if err := device.Delete(m.ctx); err != nil {
					log.Printf("delete logged-out WhatsApp device for Telegram user %d: %v", telegramID, err)
				}
			}
			delete(m.clients, telegramID)
			delete(m.devices, telegramID)
			delete(m.registered, telegramID)
			m.mu.Unlock()
			_ = m.callbackJSON(m.ctx, "/internal/status", map[string]any{"telegram_id": telegramID, "status": "logged_out"}, nil)
		}
	})
	return client
}

func (m *Manager) callbackJSONRetry(ctx context.Context, path string, payload any, out any) error {
	var err error
	for attempt := 0; attempt < 20; attempt++ {
		if err = m.callbackJSON(ctx, path, payload, out); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return fmt.Errorf("callback %s did not become available: %w", path, err)
}

func (m *Manager) callbackJSON(ctx context.Context,path string,payload any,out any) error {
	body,err:=json.Marshal(payload); if err!=nil{return err}
	req,err:=http.NewRequestWithContext(ctx,http.MethodPost,m.callback+path,bytes.NewReader(body)); if err!=nil{return err}
	req.Header.Set("Content-Type","application/json"); req.Header.Set("X-Internal-Secret",m.secret)
	resp,err:=m.http.Do(req); if err!=nil{return err}; defer resp.Body.Close()
	if resp.StatusCode<200 || resp.StatusCode>=300{return fmt.Errorf("python callback %s returned HTTP %d",path,resp.StatusCode)}
	if out!=nil{return json.NewDecoder(resp.Body).Decode(out)}
	return nil
}

func (m *Manager) saveDeviceOwner(ctx context.Context, telegramID int64, deviceID, phone, pushName string) error {
	_, err := m.ownerDB.ExecContext(ctx, `
		INSERT INTO wa_gateway_device_owners (telegram_id, device_id, phone, push_name, updated_at)
		VALUES ($1, $2, $3, $4, now())
		ON CONFLICT (telegram_id) DO UPDATE SET
			device_id = EXCLUDED.device_id,
			phone = EXCLUDED.phone,
			push_name = EXCLUDED.push_name,
			updated_at = now()
	`, telegramID, deviceID, phone, pushName)
	return err
}

func (m *Manager) deviceOwnerByID(ctx context.Context, deviceID string) (*deviceOwner, error) {
	var owner deviceOwner
	err := m.ownerDB.QueryRowContext(ctx, `
		SELECT telegram_id, device_id, phone, push_name
		FROM wa_gateway_device_owners WHERE device_id = $1
	`, deviceID).Scan(&owner.TelegramID, &owner.DeviceID, &owner.Phone, &owner.PushName)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &owner, nil
}

func (m *Manager) deleteDeviceOwner(ctx context.Context, telegramID int64) error {
	_, err := m.ownerDB.ExecContext(ctx,
		"DELETE FROM wa_gateway_device_owners WHERE telegram_id = $1", telegramID)
	return err
}

func (m *Manager) updateDeviceOwnerName(ctx context.Context, telegramID int64, name string) error {
	_, err := m.ownerDB.ExecContext(ctx,
		"UPDATE wa_gateway_device_owners SET push_name = $2, updated_at = now() WHERE telegram_id = $1",
		telegramID, name)
	return err
}

func (m *Manager) userLock(id int64) *sync.Mutex {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	lock := m.userLocks[id]
	if lock == nil {
		lock = &sync.Mutex{}
		m.userLocks[id] = lock
	}
	return lock
}

func (m *Manager) clientFor(id int64) (*whatsmeow.Client, *store.Device, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if client := m.clients[id]; client != nil {
		return client, m.devices[id], nil
	}
	device := m.container.NewDevice()
	client := m.newClient(device, id)
	m.clients[id] = client
	m.devices[id] = device
	return client, device, nil
}

func (m *Manager) RequestCode(ctx context.Context, id int64, rawPhone, method string) error {
	lock := m.userLock(id)
	lock.Lock()
	defer lock.Unlock()
	client, _, err := m.clientFor(id)
	if err != nil {
		return err
	}
	cc, phone, err := whatsmeow.SplitPhone(rawPhone)
	if err != nil {
		return err
	}
	return client.RequestCode(ctx, whatsmeow.RegisterOptions{CC: cc, Phone: phone, Method: method, VName: "User"})
}
func ensurePrimaryAccountIdentity(device *store.Device) error {
	if device == nil || device.IdentityKey == nil || device.IdentityKey.Pub == nil || device.IdentityKey.Priv == nil {
		return fmt.Errorf("device identity key is unavailable")
	}
	if device.Account != nil {
		return nil
	}

	// A newly registered primary device is its own account-signing identity.
	// Create the same ADV signatures used by the companion-pairing protocol;
	// never persist placeholder all-zero signatures.
	details, err := proto.Marshal(&waAdv.ADVDeviceIdentity{})
	if err != nil {
		return fmt.Errorf("marshal primary ADV identity: %w", err)
	}
	accountKey := append([]byte(nil), device.IdentityKey.Pub[:]...)
	privateKey := ecc.NewDjbECPrivateKey(*device.IdentityKey.Priv)

	accountMessage := append(append([]byte{}, whatsmeow.AdvAccountSignaturePrefix...), details...)
	accountSignature := ecc.CalculateSignature(privateKey, accountMessage)

	deviceMessage := append(append([]byte{}, whatsmeow.AdvDeviceSignaturePrefix...), details...)
	deviceMessage = append(deviceMessage, device.IdentityKey.Pub[:]...)
	deviceMessage = append(deviceMessage, accountKey...)
	deviceSignature := ecc.CalculateSignature(privateKey, deviceMessage)

	device.Account = &waAdv.ADVSignedDeviceIdentity{
		Details:             details,
		AccountSignatureKey: accountKey,
		AccountSignature:    accountSignature[:],
		DeviceSignature:     deviceSignature[:],
	}
	return nil
}

func (m *Manager) Register(ctx context.Context, id int64, rawPhone, code, name string) (string, error) {
	lock := m.userLock(id)
	lock.Lock()
	defer lock.Unlock()

	client, device, err := m.clientFor(id)
	if err != nil {
		return "", err
	}
	cc, phone, err := whatsmeow.SplitPhone(rawPhone)
	if err != nil {
		return "", err
	}

	// A prior HTTP request may have timed out after WhatsApp accepted the code.
	// Store.ID is set by whatsmeow.Register as soon as the server confirms the
	// registration, before its initial websocket connection is attempted. Use
	// that durable signal to make retries idempotent and never submit the code twice.
	if device.ID == nil {
		registerErr := client.Register(ctx, whatsmeow.RegisterOptions{
			CC: cc, Phone: phone, VName: name,
		}, code)
		if registerErr != nil && device.ID == nil {
			return "", registerErr
		}
		if registerErr != nil {
			log.Printf("WhatsApp accepted registration for telegram user %d but initial connect failed: %v", id, registerErr)
		}
	}
	if !client.IsConnected() {
		if connectErr := client.Connect(); connectErr != nil {
			log.Printf("connect registered WhatsApp device for telegram user %d: %v", id, connectErr)
		}
	}

	device.PushName = name
	deviceID := ""
	if device.ID != nil {
		deviceID = device.ID.String()
	}
	if deviceID == "" {
		return "", fmt.Errorf("WhatsApp registered without a device identifier")
	}
	if err = m.saveDeviceOwner(ctx, id, deviceID, rawPhone, name); err != nil {
		return "", fmt.Errorf("persist Telegram-to-WhatsApp ownership: %w", err)
	}
	if err = ensurePrimaryAccountIdentity(device); err != nil {
		return "", err
	}
	if err = device.Save(ctx); err != nil {
		return "", fmt.Errorf("WhatsApp registration succeeded but device persistence failed: %w", err)
	}
	m.mu.Lock()
	m.registered[id] = true
	m.mu.Unlock()
	callbackCtx, cancel := context.WithTimeout(m.ctx, 8*time.Second)
	defer cancel()
	callbackErr := m.callbackJSONRetry(callbackCtx, "/internal/status", map[string]any{
		"event": "registered", "telegram_id": id, "status": "registered",
		"device_id": deviceID, "phone": rawPhone, "push_name": name,
	}, nil)
	if callbackErr != nil {
		return deviceID, fmt.Errorf("WhatsApp registration is saved, but local account sync is pending: %w", callbackErr)
	}
	return deviceID, nil
}

func (m *Manager) SetName(ctx context.Context, id int64, name string) error {
	lock := m.userLock(id)
	lock.Lock()
	defer lock.Unlock()
	_, device, err := m.clientFor(id)
	if err != nil {
		return err
	}
	device.PushName = name
	if err = device.Save(ctx); err != nil {
		return err
	}
	if err = m.updateDeviceOwnerName(ctx, id, name); err != nil {
		return fmt.Errorf("update durable device owner: %w", err)
	}
	return m.callbackJSONRetry(ctx, "/internal/status", map[string]any{
		"telegram_id": id, "status": "connected", "push_name": name,
	}, nil)
}

func (m *Manager) ApproveLink(ctx context.Context, id int64, code string) error {
	lock := m.userLock(id)
	lock.Lock()
	defer lock.Unlock()
	client, _, err := m.clientFor(id)
	if err != nil {
		return err
	}
	return client.ApproveLinkCode(ctx, code)
}

func (m *Manager) Logout(ctx context.Context, id int64) error {
	lock := m.userLock(id)
	lock.Lock()
	defer lock.Unlock()
	client, device, err := m.clientFor(id)
	if err != nil {
		return err
	}
	if client.IsLoggedIn() {
		if err = client.Logout(ctx); err != nil {
			return err
		}
	} else {
		client.Disconnect()
		if device != nil {
			if err = device.Delete(ctx); err != nil {
				return fmt.Errorf("delete WhatsApp device: %w", err)
			}
		}
	}
	if err = m.deleteDeviceOwner(ctx, id); err != nil {
		return fmt.Errorf("delete durable device owner: %w", err)
	}
	m.mu.Lock()
	delete(m.clients, id)
	delete(m.devices, id)
	delete(m.registered, id)
	m.mu.Unlock()
	return nil
}
func (m *Manager) Status(id int64) map[string]any {
	lock := m.userLock(id)
	lock.Lock()
	defer lock.Unlock()
	m.mu.RLock()
	client, device := m.clients[id], m.devices[id]
	registered := m.registered[id]
	deviceID := ""
	if registered && device != nil && device.ID != nil {
		deviceID = device.ID.String()
	}
	m.mu.RUnlock()
	if client == nil {
		return map[string]any{"telegram_id": id, "status": "not_found"}
	}
	status := "disconnected"
	if client.IsConnected() {
		status = "connecting"
		if client.IsLoggedIn() {
			status = "connected"
		}
	}
	out := map[string]any{"telegram_id": id, "status": status}
	if deviceID != "" {
		out["device_id"] = deviceID
		ownerCtx, cancel := context.WithTimeout(m.ctx, 2*time.Second)
		owner, err := m.deviceOwnerByID(ownerCtx, deviceID)
		cancel()
		if err == nil && owner != nil {
			out["phone"] = owner.Phone
			out["push_name"] = owner.PushName
		}
	}
	return out
}
func (m *Manager) Close() error {
	m.mu.Lock()
	clients := make([]*whatsmeow.Client, 0, len(m.clients))
	for _, client := range m.clients {
		clients = append(clients, client)
	}
	m.clients = map[int64]*whatsmeow.Client{}
	m.devices = map[int64]*store.Device{}
	m.registered = map[int64]bool{}
	m.mu.Unlock()

	// Disconnect outside the manager mutex: client shutdown can emit events,
	// and event handlers may need the same mutex to clean up their map entries.
	for _, client := range clients {
		client.Disconnect()
	}
	var closeErr error
	if m.container != nil {
		closeErr = m.container.Close()
	}
	if m.ownerDB != nil {
		if err := m.ownerDB.Close(); closeErr == nil {
			closeErr = err
		}
	}
	return closeErr
}
