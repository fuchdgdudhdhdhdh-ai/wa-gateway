package main

import (
	"bytes"
	"context"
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

type Manager struct {
	container *sqlstore.Container
	mu sync.RWMutex
	clients map[int64]*whatsmeow.Client
	devices map[int64]*store.Device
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
	container, err := sqlstore.New(ctx, "pgx", databaseURL, nil)
	if err != nil { return nil, fmt.Errorf("open whatsmeow store: %w", err) }
	m := &Manager{container:container, clients:map[int64]*whatsmeow.Client{}, devices:map[int64]*store.Device{}, userLocks:map[int64]*sync.Mutex{}, callback:callback, secret:secret, http:&http.Client{Timeout:10*time.Second}, ctx:ctx}
	devices, err := container.GetAllDevices(ctx)
	if err != nil { _ = container.Close(); return nil, fmt.Errorf("load saved devices: %w", err) }
	for _, device := range devices {
		if device == nil || device.ID == nil {
			log.Printf("skip WhatsApp device without a JID during restore")
			continue
		}
		var restored struct { TelegramID int64 `json:"telegram_id"` }
		if err := m.callbackJSONRetry(ctx, "/internal/status", map[string]any{"event":"restore", "device_id": device.ID.String()}, &restored); err != nil || restored.TelegramID == 0 {
			continue
		}
		client := m.newClient(device, restored.TelegramID)
		m.mu.Lock(); m.clients[restored.TelegramID]=client; m.devices[restored.TelegramID]=device; m.mu.Unlock()
		if err := client.Connect(); err != nil { _ = m.callbackJSON(ctx,"/internal/status",map[string]any{"telegram_id":restored.TelegramID,"status":"disconnected","error":err.Error()},nil) }
	}
	return m,nil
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
			if device != nil {
				if err := device.Delete(m.ctx); err != nil {
					m.callbackJSON(m.ctx, "/internal/status", map[string]any{"telegram_id": telegramID, "status": "logged_out", "error": err.Error()}, nil)
				}
			}
			m.mu.Lock()
			delete(m.clients, telegramID)
			delete(m.devices, telegramID)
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
	} else if !client.IsConnected() {
		if connectErr := client.Connect(); connectErr != nil {
			log.Printf("reconnect registered WhatsApp device for telegram user %d: %v", id, connectErr)
		}
	}

	device.PushName = name
	if err = ensurePrimaryAccountIdentity(device); err != nil {
		return "", err
	}
	if err = device.Save(ctx); err != nil {
		return "", fmt.Errorf("WhatsApp registration succeeded but device persistence failed: %w", err)
	}
	deviceID := ""
	if device.ID != nil {
		deviceID = device.ID.String()
	}
	if deviceID == "" {
		return "", fmt.Errorf("WhatsApp registered without a device identifier")
	}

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
	m.mu.Lock()
	delete(m.clients, id)
	delete(m.devices, id)
	m.mu.Unlock()
	return nil
}
func (m *Manager) Status(id int64) map[string]any {
	lock := m.userLock(id)
	lock.Lock()
	defer lock.Unlock()
	m.mu.RLock()
	client, device := m.clients[id], m.devices[id]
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
	out:=map[string]any{"telegram_id":id,"status":status};if device!=nil&&device.ID!=nil{out["device_id"]=device.ID.String()};return out
}
func (m *Manager) Close() error {
	m.mu.Lock()
	clients := make([]*whatsmeow.Client, 0, len(m.clients))
	for _, client := range m.clients {
		clients = append(clients, client)
	}
	m.clients = map[int64]*whatsmeow.Client{}
	m.devices = map[int64]*store.Device{}
	m.mu.Unlock()

	// Disconnect outside the manager mutex: client shutdown can emit events,
	// and event handlers may need the same mutex to clean up their map entries.
	for _, client := range clients {
		client.Disconnect()
	}
	if m.container != nil {
		return m.container.Close()
	}
	return nil
}
