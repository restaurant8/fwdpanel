package main

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

var reservedTargets = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("::/96"), netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("fec0::/10"),
}

// 只做静态检查。域名由实际拨号节点在解析后逐个地址检查，面板不代用户解析目标。
func publicTarget(target string) bool {
	host, _, err := net.SplitHostPort(target)
	if err != nil {
		return false
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if ip, e := netip.ParseAddr(host); e == nil {
		ip = ip.Unmap()
		if ip.Zone() != "" || !ip.IsGlobalUnicast() || ip.IsPrivate() {
			return false
		}
		for _, prefix := range reservedTargets {
			if prefix.Contains(ip) {
				return false
			}
		}
		return true
	}
	return host != "localhost" && !strings.HasSuffix(host, ".localhost") && !strings.HasSuffix(host, ".local") && validProbeHost(host)
}

// 所有新建、编辑及批量入口使用同一事务。先锁定规则所属账号，再锁入口行，
// 让规则配额和同入口端口检查在多数据库上串行。旧库即便有重复端口也不删改历史规则。
func saveRule(c *gin.Context, r *Rule, req *ruleReq, name string) error {
	return ruleTransaction(c, r.UserID, func(tx *gorm.DB) error {
		var owner User
		if err := lockRow(tx).First(&owner, "id=?", r.UserID).Error; err != nil {
			return err
		}
		if !owner.Enabled {
			return writeError{403, "规则所属用户已被禁用"}
		}
		var before Rule
		if r.ID != 0 {
			if err := lockRow(tx).First(&before, "id=? AND user_id=?", r.ID, r.UserID).Error; err != nil {
				return err
			}
			if !before.UpdatedAt.Equal(r.UpdatedAt) || req.Version != nil && !before.UpdatedAt.Equal(*req.Version) {
				return writeError{409, "规则已被修改，请刷新后重试"}
			}
		}
		if err := applyRuleReq(tx, &owner, r, req); err != nil {
			return writeError{400, err.Error()}
		}
		if r.ID == 0 {
			if err := checkQuota(tx, &owner, 1); err != nil {
				return writeError{400, err.Error()}
			}
		}
		if name != "" {
			group := RuleGroup{UserID: r.UserID, Name: name}
			if err := tx.Where("user_id=? AND name=?", r.UserID, name).FirstOrCreate(&group).Error; err != nil {
				return err
			}
			r.GroupID = group.ID
		}
		if r.ID == 0 {
			return tx.Create(r).Error
		}
		if r.InGroupID != before.InGroupID || r.OutGroupID != before.OutGroupID {
			if err := archiveTraffic(tx, []Rule{before}); err != nil {
				return err
			}
		}
		return tx.Model(&Rule{}).Where("id=? AND user_id=?", r.ID, r.UserID).
			Select("Name", "InGroupID", "OutGroupID", "ListenPort", "Targets", "LB", "Paused", "SpeedLimit", "GroupID",
				"AcceptPP", "SendPP", "IPLimit", "ConnLimit", "TLSConfig", "PublicOnly").Updates(r).Error
	})
}

func ruleTransaction(c *gin.Context, userID uint, write func(*gorm.DB) error) error {
	if me(c).ID != userID {
		return adminWrite(c, write)
	}
	return sessionTransaction(c, write)
}

func deleteRule(c *gin.Context, r *Rule) error {
	return ruleTransaction(c, r.UserID, func(tx *gorm.DB) error {
		var before Rule
		if err := lockRow(tx).First(&before, "id=? AND user_id=?", r.ID, r.UserID).Error; err != nil {
			return err
		}
		if err := archiveTraffic(tx, []Rule{before}); err != nil {
			return err
		}
		return tx.Delete(&before).Error
	})
}

func ruleWriteMessage(err error) string {
	var input writeError
	if errors.As(err, &input) {
		return input.message
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "用户或规则不存在"
	}
	return "保存失败，请检查最新状态"
}

func checkTargetPolicy(tx *gorm.DB, owner *User, r *Rule, targets string) error {
	var site siteSettings
	if err := readKV(tx, "site", &site); err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("暂时无法验证目标访问策略")
	}
	r.PublicOnly = !owner.Admin && site.PublicOnly
	if r.PublicOnly {
		for target := range strings.SplitSeq(targets, "\n") {
			if !publicTarget(target) {
				return fmt.Errorf("当前站点只允许普通用户转发到公网地址")
			}
		}
	}
	return nil
}
