package whatsmeow

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/pbkdf2"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"go.mau.fi/whatsmeow/util/hkdfutil"
	"go.mau.fi/whatsmeow/util/keys"
)

const linkCodeTTL = 160 * time.Second

type pendingLink struct {
	jid       types.JID
	ref       []byte
	companion []byte
	code      string
	expires   time.Time

	kp   *keys.KeyPair
	salt []byte
	iv   []byte
}

var (
	pendingLinkLock sync.Mutex
	pendingLinkCur  *pendingLink
)

func stripDashes(code string) string {
	return strings.ReplaceAll(strings.TrimSpace(code), "-", "")
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// HandleLinkCodeRequest вызывать из обработчика уведомлений при stage=companion_hello.
func (cli *Client) HandleLinkCodeRequest(ctx context.Context, node *waBinary.Node) error {
	if !cli.IsLoggedIn() {
		return errors.New("устройство не авторизовано")
	}
	ag := node.AttrGetter()
	if ag.OptionalString("stage") != "companion_hello" {
		return nil
	}
	companionNode, ok := node.GetOptionalChildByTag("link_code_pairing_wrapped_companion_ephemeral_pub")
	if !ok {
		return errors.New("нет companion-ключа в запросе")
	}
	companion, _ := companionNode.Content.([]byte)
	refNode, ok := node.GetOptionalChildByTag("link_code_pairing_ref")
	if !ok {
		return errors.New("нет link_code_pairing_ref")
	}
	ref, _ := refNode.Content.([]byte)

	pl := &pendingLink{
		jid:       ag.JID("jid"),
		ref:       ref,
		companion: companion,
		expires:   time.Now().Add(linkCodeTTL),
	}
	pendingLinkLock.Lock()
	pendingLinkCur = pl
	pendingLinkLock.Unlock()

	cli.dispatchEvent(&events.LinkCodeRequest{Platform: ag.OptionalString("companion_platform_display")})
	return nil
}

func currentPendingLink() (*pendingLink, error) {
	pendingLinkLock.Lock()
	defer pendingLinkLock.Unlock()
	if pendingLinkCur == nil {
		return nil, errors.New("нет ожидающего запроса на привязку")
	}
	if time.Now().After(pendingLinkCur.expires) {
		pendingLinkCur = nil
		return nil, errors.New("срок действия запроса истёк")
	}
	return pendingLinkCur, nil
}

func (cli *Client) ApproveLinkCode(ctx context.Context, code string) error {
	pl, err := currentPendingLink()
	if err != nil {
		return err
	}
	code = stripDashes(code)
	if len(code) != 8 {
		return fmt.Errorf("код должен содержать 8 символов, получено %d", len(code))
	}
	pl.code = code
	pl.salt = randomBytes(32)
	pl.iv = randomBytes(16)
	pl.kp = keys.NewKeyPair()

	key := pbkdf2.Key([]byte(code), pl.salt, 2<<16, 32, sha256.New)
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	enc := make([]byte, 32)
	cipher.NewCTR(block, pl.iv).XORKeyStream(enc, pl.kp.Pub[:])
	wrapped := concatBytes(pl.salt, pl.iv, enc)

	_, err = cli.sendIQ(ctx, infoQuery{
		Namespace: "md",
		Type:      iqSet,
		To:        types.ServerJID,
		Content: []waBinary.Node{{
			Tag:   "link_code_companion_reg",
			Attrs: waBinary.Attrs{"jid": pl.jid, "stage": "primary_hello"},
			Content: []waBinary.Node{
				{Tag: "link_code_pairing_wrapped_primary_ephemeral_pub", Content: wrapped},
				{Tag: "primary_identity_pub", Content: cli.Store.IdentityKey.Pub[:]},
				{Tag: "link_code_pairing_ref", Content: pl.ref},
			},
		}},
	})
	return err
}

// finishLinkCode вызывать из обработчика уведомлений со стадией companion_finish.
func (cli *Client) finishLinkCode(ctx context.Context, node *waBinary.Node) error {
	pl, err := currentPendingLink()
	if err != nil {
		return err
	}
	if pl.kp == nil {
		return errors.New("primary_hello ещё не отправлен")
	}
	defer func() {
		pendingLinkLock.Lock()
		pendingLinkCur = nil
		pendingLinkLock.Unlock()
	}()

	refNode, ok := node.GetOptionalChildByTag("link_code_pairing_ref")
	if !ok {
		return errors.New("нет link_code_pairing_ref в уведомлении")
	}
	ref, _ := refNode.Content.([]byte)
	if string(ref) != string(pl.ref) {
		return errors.New("несовпадение link_code_pairing_ref")
	}

	bundleNode, ok := node.GetOptionalChildByTag("link_code_pairing_wrapped_key_bundle")
	if !ok {
		return errors.New("нет key bundle в уведомлении")
	}
	bundle, _ := bundleNode.Content.([]byte)
	if len(bundle) < 44 {
		return fmt.Errorf("короткий key bundle: %d", len(bundle))
	}
	if len(pl.companion) < 80 {
		return fmt.Errorf("короткий companion-ключ: %d", len(pl.companion))
	}

	key := pbkdf2.Key([]byte(pl.code), pl.salt, 2<<16, 32, sha256.New)
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	companionPub := make([]byte, 32)
	cipher.NewCTR(block, pl.iv).XORKeyStream(companionPub, pl.companion[48:80])

	shared, err := curve25519.X25519(pl.kp.Priv[:], companionPub)
	if err != nil {
		return fmt.Errorf("общий секрет: %w", err)
	}
	encKey := hkdfutil.SHA256(shared, bundle[0:32],
		[]byte("link_code_pairing_key_bundle_encryption_key"), 32)
	bundleBlock, err := aes.NewCipher(encKey)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(bundleBlock)
	if err != nil {
		return err
	}
	if _, err = gcm.Open(nil, bundle[32:44], bundle[44:], nil); err != nil {
		return fmt.Errorf("key bundle не расшифрован: %w", err)
	}

	_, err = cli.sendIQ(ctx, infoQuery{
		Namespace: "md",
		Type:      iqSet,
		To:        types.ServerJID,
		Content: []waBinary.Node{{
			Tag:   "link_code_companion_reg",
			Attrs: waBinary.Attrs{"jid": pl.jid, "stage": "primary_finish"},
			Content: []waBinary.Node{
				{Tag: "link_code_pairing_ref", Content: pl.ref},
			},
		}},
	})
	if err != nil {
		return err
	}
	cli.dispatchEvent(&events.LinkCodeSuccess{})
	return nil
}
