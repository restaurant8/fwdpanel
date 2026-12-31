package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var errSettingConflict = errors.New("设置已由其他操作修改，请刷新后核对")

func settingTag(raw string) string { return fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(raw))) }

func checkSetting(tx *gorm.DB, key, tag string) error {
	var row KV
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&row, &KV{Key: key}).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if tag == "" && row.Key != "" || tag != "" && tag != settingTag(row.Value) {
		return errSettingConflict
	}
	return nil
}
func saveSetting(tx *gorm.DB, key, tag, raw string) error {
	if err := checkSetting(tx, key, tag); err != nil {
		return err
	}
	if tag == "" || tag == settingTag("") {
		return tx.Create(&KV{Key: key, Value: raw}).Error
	}
	return tx.Model(&KV{Key: key}).Update("value", raw).Error
}
func validSetting(key string, raw []byte) bool {
	switch key {
	case "plans":
		var ps []plan
		if json.Unmarshal(raw, &ps) != nil || ps == nil || len(ps) > 2000 {
			return false
		}
		seen := map[uint]bool{}
		for _, p := range ps {
			if !p.valid() || seen[p.ID] || strings.TrimSpace(p.Name) == "" {
				return false
			}
			seen[p.ID] = true
		}
	case "redeem":
		var codes []redeemCode
		if json.Unmarshal(raw, &codes) != nil || codes == nil || len(codes) > 10000 {
			return false
		}
		keys, ids := map[string]bool{}, map[uint]bool{}
		for _, c := range codes {
			if c.ID == 0 || ids[c.ID] || keys[c.Code] || c.Code == "" || len(c.Code) > 256 || strings.TrimSpace(c.Code) != c.Code || c.PlanID == 0 || c.Discount < 0 || c.Discount > 100 || c.Remain < 0 {
				return false
			}
			keys[c.Code], ids[c.ID] = true, true
		}
	case "invite":
		var cfg inviteConfig
		return json.Unmarshal(raw, &cfg) == nil && cfg.Rate >= 0 && cfg.Rate <= 100
	case "pay":
		var cfg payConfig
		if json.Unmarshal(raw, &cfg) != nil || cfg.MinRecharge < 0 || !validMoney(cfg.MinRecharge) || cfg.Channels == nil || len(cfg.Channels) > 100 {
			return false
		}
		seen := map[string]bool{}
		for _, ch := range cfg.Channels {
			if ch.Name == "" || seen[ch.Name] || ch.Fee < 0 || ch.Fee > 1000 || len(paymentCurrency(&ch)) > 32 || ch.CallbackHost != "" && cleanPanelOrigin(ch.CallbackHost, true) == "" {
				return false
			}
			seen[ch.Name] = true
			if !ch.Enabled {
				continue
			}
			if ch.Secret == "" || ch.Type != "cryptomus" && !paymentURL(ch.URL) {
				return false
			}
			switch ch.Type {
			case "epay", "cryptomus":
				if ch.PID == "" {
					return false
				}
			case "tokenpay", "epusdt":
			default:
				return false
			}
		}
	}
	return true
}
