package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const maxPanelBackups = 5

// The public key is delivered only through an existing trusted sync. An offline
// node must be able to verify a fresh challenge after a panel process restart.
var backupSigner ed25519.PrivateKey
var backupPublic string

func loadBackupSigner(conn *gorm.DB) (ed25519.PrivateKey, error) {
	const name = "node_backup_signer"
	var row KV
	err := conn.Where(&KV{Key: name}).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		seed := make([]byte, ed25519.SeedSize)
		rand.Read(seed)
		raw, _ := json.Marshal(seed)
		if err = conn.Clauses(clause.OnConflict{DoNothing: true}).Create(&KV{Key: name, Value: string(raw)}).Error; err != nil {
			return nil, err
		}
		err = conn.Where(&KV{Key: name}).First(&row).Error
	}
	if err != nil {
		return nil, err
	}
	var seed []byte
	if json.Unmarshal([]byte(row.Value), &seed) != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("备用通信地址签名密钥损坏，请从面板数据库备份恢复")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

type panelBackups struct {
	Revision uint64   `json:"revision"`
	URLs     []string `json:"urls"`
	Key      string   `json:"key,omitempty"`
}

type backupReport struct {
	Primary   string   `json:"primary"`
	Revision  uint64   `json:"revision"`
	Ready     []string `json:"ready,omitempty"`
	Failed    []string `json:"failed,omitempty"`
	SaveError bool     `json:"save_error,omitempty"`
}

func cleanBackups(list []string, primary string) ([]string, bool) {
	if len(list) > maxPanelBackups {
		return nil, false
	}
	out := make([]string, 0, len(list))
	for _, raw := range list {
		host := cleanPanelOrigin(strings.TrimSpace(raw), false)
		if host == "" || host == primary || slices.Contains(out, host) {
			return nil, false
		}
		out = append(out, host)
	}
	return out, true
}

// Do not expose arbitrary device-supplied addresses or status text in the UI.
func sanitizeBackupReport(r *backupReport, p *nodeAddressPolicy) *backupReport {
	if r == nil || len(r.Ready)+len(r.Failed) > maxPanelBackups {
		return nil
	}
	primary := cleanPanelOrigin(r.Primary, false)
	if primary == "" {
		return nil
	}
	valid := &backupReport{Primary: primary, Revision: r.Revision, SaveError: r.SaveError}
	for _, u := range p.Backups {
		if slices.Contains(r.Failed, u) {
			valid.Failed = append(valid.Failed, u)
		} else if slices.Contains(r.Ready, u) {
			valid.Ready = append(valid.Ready, u)
		}
	}
	return valid
}

func backupOffer(p *nodeAddressPolicy) *panelBackups {
	info := &panelBackups{Revision: p.Revision, URLs: p.Backups}
	if len(info.URLs) > 0 {
		info.Key = backupPublic
	}
	return info
}

func backupMessage(host, nonce string, home bool) []byte {
	role := "standby"
	if home {
		role = "home"
	}
	return []byte("fwdpanel/backup/v1\x00" + role + "\x00" + host + "\x00" + nonce)
}

// Standby probes require current membership. A node's original home can be a
// different alias during staged migration. The two proofs are not interchangeable.
func handleBackupCheck(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	host := cleanPanelOrigin("https://"+c.Request.Host, false)
	var probe struct {
		Challenge string `json:"challenge"`
		Home      bool   `json:"home,omitempty"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 512)
	if len(backupSigner) != ed25519.PrivateKeySize || host == "" || c.ShouldBindJSON(&probe) != nil || len(probe.Challenge) != 64 ||
		(!probe.Home && !slices.Contains(currentAddress().Backups, host)) {
		c.Status(http.StatusForbidden)
		return
	}
	if _, err := hex.DecodeString(probe.Challenge); err != nil {
		c.Status(http.StatusForbidden)
		return
	}
	sig := ed25519.Sign(backupSigner, backupMessage(host, probe.Challenge, probe.Home))
	c.JSON(http.StatusOK, gin.H{"signature": hex.EncodeToString(sig)})
}

func backupWSTarget(mode, host string) bool {
	origin := cleanPanelOrigin("https://"+host, false)
	return origin != "" && (mode == "home" || (mode == "standby" && slices.Contains(currentAddress().Backups, origin)))
}
