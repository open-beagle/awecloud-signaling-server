// Package headscale 提供 Headscale API 客户端和 ACL 同步功能
package headscale

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/open-beagle/awecloud-signaling-server/internal/common/logger"
	"github.com/open-beagle/awecloud-signaling-server/internal/server/db"
	"github.com/open-beagle/awecloud-signaling-server/internal/server/model"
)

// ACLPolicy Headscale ACL 策略结构
type ACLPolicy struct {
	Groups    map[string][]string `json:"groups,omitempty"`
	TagOwners map[string][]string `json:"tagOwners,omitempty"`
	ACLs      []ACLRule           `json:"acls,omitempty"`
	SSH       []SSHRule           `json:"ssh,omitempty"`
}

// ACLRule ACL 规则
type ACLRule struct {
	Action string   `json:"action"`
	Src    []string `json:"src"`
	Dst    []string `json:"dst"`
}

// SSHRule SSH 访问规则
type SSHRule struct {
	Action string   `json:"action"`
	Src    []string `json:"src"`
	Dst    []string `json:"dst"`
	Users  []string `json:"users,omitempty"`
}

type unifiedHostSSHAccess struct {
	SrcTag     string
	DstTag     string
	TargetPort int
	SSHUsers   []string
}

// ACLSyncService ACL 同步服务
type ACLSyncService struct {
	client            *Client
	refresher         *SnapshotRefresher
	onRDPGrantExpired func(targetNodeID uint64, ownerUserID uint64, granteeUserID uint64)
	setTagsOverride   func(ctx context.Context, nodeID uint64, tags []string) error
	mutex             sync.Mutex
}

// NewACLSyncService 创建 ACL 同步服务
func NewACLSyncService(client *Client) *ACLSyncService {
	return &ACLSyncService{
		client: client,
	}
}

// SetRefresher 设置 SnapshotRefresher
func (s *ACLSyncService) SetRefresher(refresher *SnapshotRefresher) {
	s.refresher = refresher
}

// SetRDPGrantExpiryHook 设置跨用户 Desktop RDP 授权到期回调（用于即时推送 DataStream 断开会话）
func (s *ACLSyncService) SetRDPGrantExpiryHook(fn func(targetNodeID uint64, ownerUserID uint64, granteeUserID uint64)) {
	s.onRDPGrantExpired = fn
}

func (s *ACLSyncService) applyNodeTags(ctx context.Context, nodeID uint64, tags []string) error {
	if s.setTagsOverride != nil {
		return s.setTagsOverride(ctx, nodeID, tags)
	}
	return s.client.SetTags(ctx, nodeID, tags)
}

// SyncACL 同步 ACL 规则到 Headscale
func (s *ACLSyncService) SyncACL(ctx context.Context) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}

	logger.Info("开始同步 ACL 规则到 Headscale")

	policy, err := s.generateACLPolicy(ctx)
	if err != nil {
		return fmt.Errorf("生成 ACL 策略失败: %w", err)
	}
	policy, err = s.mergeStoredACLPolicyBaseline(ctx, policy)
	if err != nil {
		return fmt.Errorf("合并旧 ACL 基线失败: %w", err)
	}

	policyJSON, err := json.MarshalIndent(policy, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化 ACL 策略失败: %w", err)
	}

	var lastErr error
	for i := 0; i < 3; i++ {
		err := s.client.SetPolicy(ctx, string(policyJSON))
		if err == nil {
			logger.Infof("ACL 规则同步完成，共 %d 条规则", len(policy.ACLs))
			return nil
		}

		lastErr = err
		logger.Warnf("ACL 同步失败 (尝试 %d/3): %v", i+1, err)

		if i < 2 {
			time.Sleep(time.Duration(i+1) * time.Second)
		}
	}

	logger.Errorf("ACL 同步最终失败: %v", lastErr)
	return fmt.Errorf("设置 ACL 策略失败（已重试 3 次）: %w", lastErr)
}

func (s *ACLSyncService) mergeStoredACLPolicyBaseline(ctx context.Context, generated *ACLPolicy) (*ACLPolicy, error) {
	var config model.SystemConfig
	err := db.DB.WithContext(ctx).Where("key = ?", model.ConfigHeadscaleACLBaseline).First(&config).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return generated, nil
		}
		return nil, err
	}
	var baseline ACLPolicy
	if err := json.Unmarshal([]byte(config.Value), &baseline); err != nil {
		return nil, fmt.Errorf("baseline JSON 无效: %w", err)
	}
	return mergeACLPolicies(&baseline, generated)
}

func mergeACLPolicies(baseline, generated *ACLPolicy) (*ACLPolicy, error) {
	if baseline == nil || generated == nil {
		return nil, fmt.Errorf("baseline 和 generated policy 均不能为空")
	}
	result := &ACLPolicy{Groups: map[string][]string{}, TagOwners: map[string][]string{}}
	for name, members := range baseline.Groups {
		result.Groups[name] = append([]string(nil), members...)
	}
	for name, members := range generated.Groups {
		if existing, ok := result.Groups[name]; ok && !stringSetsEqual(existing, members) {
			return nil, fmt.Errorf("Group %s 在 baseline 与 ZTNA 中定义冲突", name)
		}
		result.Groups[name] = append([]string(nil), members...)
	}
	for tag, owners := range baseline.TagOwners {
		result.TagOwners[tag] = append([]string(nil), owners...)
	}
	for tag, owners := range generated.TagOwners {
		result.TagOwners[tag] = unionStrings(result.TagOwners[tag], owners)
	}
	result.ACLs = appendUniqueJSON(result.ACLs, baseline.ACLs)
	result.ACLs = appendUniqueJSON(result.ACLs, generated.ACLs)
	result.SSH = appendUniqueJSON(result.SSH, baseline.SSH)
	result.SSH = appendUniqueJSON(result.SSH, generated.SSH)
	return result, nil
}

func appendUniqueJSON[T any](dst, values []T) []T {
	seen := make(map[string]struct{}, len(dst)+len(values))
	for _, value := range dst {
		encoded, _ := json.Marshal(value)
		seen[string(encoded)] = struct{}{}
	}
	for _, value := range values {
		encoded, _ := json.Marshal(value)
		key := string(encoded)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		dst = append(dst, value)
	}
	return dst
}

func unionStrings(left, right []string) []string {
	seen := make(map[string]struct{}, len(left)+len(right))
	result := make([]string, 0, len(left)+len(right))
	for _, values := range [][]string{left, right} {
		for _, value := range values {
			if _, ok := seen[value]; ok {
				continue
			}
			seen[value] = struct{}{}
			result = append(result, value)
		}
	}
	sort.Strings(result)
	return result
}

func stringSetsEqual(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	return slices.Equal(unionStrings(nil, left), unionStrings(nil, right))
}

// FullSync 完整同步：先同步 Node Tag，再同步 ACL 规则
// 所有 API 操作（分组成员变更、ACL 权限变更等）应调用此方法，
// 确保节点 Tag 和 ACL 规则同时更新，避免 Tag 未同步导致 ACL 规则不生效
func (s *ACLSyncService) FullSync(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	// 先同步 Node Tag（确保节点有正确的分组标签）
	if err := s.SyncAllNodeTags(ctx); err != nil {
		logger.Warnf("FullSync: Node Tag 同步失败: %v", err)
		// 不中断，继续同步 ACL
	}

	// 再同步 ACL 规则
	if err := s.SyncACL(ctx); err != nil {
		return fmt.Errorf("FullSync: ACL 同步失败: %w", err)
	}

	return nil
}

// GenerateACLPolicy 根据数据库配置生成 ACL 策略（导出供验证工具与测试复用）
func (s *ACLSyncService) GenerateACLPolicy(ctx context.Context) (*ACLPolicy, error) {
	return s.generateACLPolicy(ctx)
}

// generateACLPolicy 根据数据库配置生成 ACL 策略
// 使用新的统一模型：User, Node, Group, GroupMember
// Tag 格式:
//   - 身份 Tag: tag:agent-{name} / tag:client-{name}
//   - 分组 Tag: tag:group-{group.name}
func (s *ACLSyncService) generateACLPolicy(ctx context.Context) (*ACLPolicy, error) {
	policy := &ACLPolicy{
		Groups:    make(map[string][]string),
		TagOwners: make(map[string][]string),
		ACLs:      []ACLRule{},
	}

	usedTags := make(map[string]bool)

	// 生成所有用户的身份 Tag
	var users []model.User
	db.DB.WithContext(ctx).Find(&users)
	for _, user := range users {
		tagName := fmt.Sprintf("tag:%s-%s", user.Role, user.Name)
		usedTags[tagName] = true
	}

	// 生成所有分组的 Tag
	var groups []model.Group
	db.DB.WithContext(ctx).Find(&groups)
	for _, group := range groups {
		tagName := fmt.Sprintf("tag:group-%s", group.Name)
		usedTags[tagName] = true
	}

	// 1. 分组内互访规则 - 同一分组的成员可以互相访问
	for _, group := range groups {
		tagName := fmt.Sprintf("tag:group-%s", group.Name)
		rule := ACLRule{
			Action: "accept",
			Src:    []string{tagName},
			Dst:    []string{fmt.Sprintf("%s:*", tagName)},
		}
		policy.ACLs = append(policy.ACLs, rule)
	}

	// 2. 服务授权规则 - 用户级别
	var serviceUserPerms []model.AclServiceUserPermission
	db.DB.WithContext(ctx).Preload("Service").Preload("Service.User").Preload("User").Find(&serviceUserPerms)

	for _, perm := range serviceUserPerms {
		if perm.Service == nil || perm.User == nil || perm.Service.User == nil {
			continue
		}

		srcTag := fmt.Sprintf("tag:%s-%s", perm.User.Role, perm.User.Name)
		dstTag := fmt.Sprintf("tag:%s-%s", perm.Service.User.Role, perm.Service.User.Name)
		usedTags[srcTag] = true
		usedTags[dstTag] = true

		port := extractPort(perm.Service.SourceAddr)
		rule := ACLRule{
			Action: "accept",
			Src:    []string{srcTag},
			Dst:    []string{fmt.Sprintf("%s:%s", dstTag, port)},
		}
		policy.ACLs = append(policy.ACLs, rule)
	}

	// 3. 服务授权规则 - 分组级别
	var serviceGroupPerms []model.AclServiceGroupPermission
	db.DB.WithContext(ctx).Preload("Service").Preload("Service.User").Preload("Group").Find(&serviceGroupPerms)

	for _, perm := range serviceGroupPerms {
		if perm.Service == nil || perm.Group == nil || perm.Service.User == nil {
			continue
		}

		srcTag := fmt.Sprintf("tag:group-%s", perm.Group.Name)
		dstTag := fmt.Sprintf("tag:%s-%s", perm.Service.User.Role, perm.Service.User.Name)
		usedTags[srcTag] = true
		usedTags[dstTag] = true

		port := extractPort(perm.Service.SourceAddr)
		rule := ACLRule{
			Action: "accept",
			Src:    []string{srcTag},
			Dst:    []string{fmt.Sprintf("%s:%s", dstTag, port)},
		}
		policy.ACLs = append(policy.ACLs, rule)
	}

	// 4. 用户授权规则 - 用户级别（访问某个 Agent 的所有端口）
	var userUserPerms []model.AclUserUserPermission
	db.DB.WithContext(ctx).Preload("TargetUser").Preload("GrantedUser").Find(&userUserPerms)

	for _, perm := range userUserPerms {
		if perm.TargetUser == nil || perm.GrantedUser == nil {
			continue
		}

		srcTag := fmt.Sprintf("tag:%s-%s", perm.GrantedUser.Role, perm.GrantedUser.Name)
		dstTag := fmt.Sprintf("tag:%s-%s", perm.TargetUser.Role, perm.TargetUser.Name)
		usedTags[srcTag] = true
		usedTags[dstTag] = true

		rule := ACLRule{
			Action: "accept",
			Src:    []string{srcTag},
			Dst:    []string{fmt.Sprintf("%s:*", dstTag)},
		}
		policy.ACLs = append(policy.ACLs, rule)
	}

	// 5. 用户授权规则 - 分组级别
	var userGroupPerms []model.AclUserGroupPermission
	db.DB.WithContext(ctx).Preload("TargetUser").Preload("Group").Find(&userGroupPerms)

	for _, perm := range userGroupPerms {
		if perm.TargetUser == nil || perm.Group == nil {
			continue
		}

		srcTag := fmt.Sprintf("tag:group-%s", perm.Group.Name)
		dstTag := fmt.Sprintf("tag:%s-%s", perm.TargetUser.Role, perm.TargetUser.Name)
		usedTags[srcTag] = true
		usedTags[dstTag] = true

		rule := ACLRule{
			Action: "accept",
			Src:    []string{srcTag},
			Dst:    []string{fmt.Sprintf("%s:*", dstTag)},
		}
		policy.ACLs = append(policy.ACLs, rule)
	}

	// 6. 分组授权规则 - 用户级别（访问某个分组的所有端口）
	var groupUserPerms []model.AclGroupUserPermission
	db.DB.WithContext(ctx).Preload("TargetGroup").Preload("User").Find(&groupUserPerms)

	for _, perm := range groupUserPerms {
		if perm.TargetGroup == nil || perm.User == nil {
			continue
		}

		srcTag := fmt.Sprintf("tag:%s-%s", perm.User.Role, perm.User.Name)
		dstTag := fmt.Sprintf("tag:group-%s", perm.TargetGroup.Name)
		usedTags[srcTag] = true
		usedTags[dstTag] = true

		rule := ACLRule{
			Action: "accept",
			Src:    []string{srcTag},
			Dst:    []string{fmt.Sprintf("%s:*", dstTag)},
		}
		policy.ACLs = append(policy.ACLs, rule)
	}

	// 7. 分组授权规则 - 分组级别
	var groupGroupPerms []model.AclGroupGroupPermission
	db.DB.WithContext(ctx).Preload("TargetGroup").Preload("GrantedGroup").Find(&groupGroupPerms)

	for _, perm := range groupGroupPerms {
		if perm.TargetGroup == nil || perm.GrantedGroup == nil {
			continue
		}

		srcTag := fmt.Sprintf("tag:group-%s", perm.GrantedGroup.Name)
		dstTag := fmt.Sprintf("tag:group-%s", perm.TargetGroup.Name)
		usedTags[srcTag] = true
		usedTags[dstTag] = true

		rule := ACLRule{
			Action: "accept",
			Src:    []string{srcTag},
			Dst:    []string{fmt.Sprintf("%s:*", dstTag)},
		}
		policy.ACLs = append(policy.ACLs, rule)
	}

	// 生成 tagOwners
	for tag := range usedTags {
		policy.TagOwners[tag] = []string{}
	}

	// 8. 同用户节点互访规则 — Client 用户的多个设备（Desktop、CloudIDE 等）之间互相访问
	// Tunnel 服务身份由 Token 关联确认，撤销后也不得恢复同账号全端口授权。
	var tunnelUserIDs []uint64
	if err := db.DB.WithContext(ctx).Model(&model.DeployToken{}).
		Where("mode = ?", "tunnel").Distinct("user_id").Pluck("user_id", &tunnelUserIDs).Error; err != nil {
		return nil, fmt.Errorf("查询 Tunnel DeployToken 失败（服务账号身份）: %w", err)
	}
	for _, user := range users {
		if user.Role == model.UserRoleClient && !slices.Contains(tunnelUserIDs, user.ID) {
			tagName := fmt.Sprintf("tag:client-%s", user.Name)
			usedTags[tagName] = true
			policy.TagOwners[tagName] = []string{}
			rule := ACLRule{
				Action: "accept",
				Src:    []string{tagName},
				Dst:    []string{fmt.Sprintf("%s:*", tagName)},
			}
			policy.ACLs = append(policy.ACLs, rule)
		}
	}

	// 9. Tunnel 服务账号互访规则（专用出站隧道自动放行到目标 Agent）
	var tunnelTokens []model.DeployToken
	if err := db.DB.WithContext(ctx).
		Scopes(model.ActiveTunnelTokenScope).
		Preload("User").
		Find(&tunnelTokens).Error; err != nil {
		return nil, fmt.Errorf("查询 Tunnel DeployToken 失败: %w", err)
	}
	for _, token := range tunnelTokens {
		if token.User == nil || token.User.Name == "" || token.TargetAgentName == "" {
			continue
		}
		srcTag := fmt.Sprintf("tag:client-%s", token.User.Name)
		usedTags[srcTag] = true
		policy.TagOwners[srcTag] = []string{}

		targetTags := []string{fmt.Sprintf("tag:agent-%s", token.TargetAgentName)}
		var agentNode model.Node
		err := db.DB.WithContext(ctx).Preload("User").Where("name = ? AND type = ?", token.TargetAgentName, model.NodeTypeAgent).First(&agentNode).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("查询 Agent 节点失败 (name=%s): %w", token.TargetAgentName, err)
		}
		if err == nil && agentNode.User != nil && agentNode.User.Name != "" {
			agentUserTag := fmt.Sprintf("tag:agent-%s", agentNode.User.Name)
			if agentUserTag != targetTags[0] {
				targetTags = append(targetTags, agentUserTag)
			}
		}

		// 解析端口配置，检查是否启用了 K8s API 以及非 K8s ProxyService 绑定端口
		k8sAPIEnabled := false
		proxyPortSet := make(map[int]bool)
		if token.PortsConfig != "" {
			var cfg struct {
				K8sAPIEnabled bool `json:"k8s_api_enabled"`
				Ports         []struct {
					ResourceID string `json:"resource_id"`
					TargetPort int    `json:"target_port"`
					PortNumber int    `json:"port_number"`
					LocalPort  int    `json:"local_port"`
				} `json:"ports"`
			}
			if err := json.Unmarshal([]byte(token.PortsConfig), &cfg); err == nil {
				k8sAPIEnabled = cfg.K8sAPIEnabled
				for _, p := range cfg.Ports {
					if !strings.HasPrefix(strings.TrimSpace(p.ResourceID), "proxy:") || p.LocalPort <= 0 {
						continue
					}
					port := p.TargetPort
					if port <= 0 {
						port = p.PortNumber
					}
					if port > 0 && port <= 65535 {
						proxyPortSet[port] = true
					}
				}
			}
		}
		proxyPorts := make([]int, 0, len(proxyPortSet))
		for p := range proxyPortSet {
			proxyPorts = append(proxyPorts, p)
		}
		sort.Ints(proxyPorts)

		for _, aTag := range targetTags {
			usedTags[aTag] = true
			policy.TagOwners[aTag] = []string{}

			dsts := []string{fmt.Sprintf("%s:50051", aTag)}
			if k8sAPIEnabled {
				dsts = append(dsts, fmt.Sprintf("%s:6443", aTag))
			}
			for _, pp := range proxyPorts {
				if pp != 50051 && (!k8sAPIEnabled || pp != 6443) {
					dsts = append(dsts, fmt.Sprintf("%s:%d", aTag, pp))
				}
			}

			rule := ACLRule{
				Action: "accept",
				Src:    []string{srcTag},
				Dst:    dsts,
			}
			policy.ACLs = append(policy.ACLs, rule)
		}
	}

	// 10. 跨用户 Desktop RDP 临时授权规则（仅放行设备级标签 tag:rdp-node-<node_id>:3389）
	// RDP 授权查询失败时仅跳过 RDP 规则，不得阻断 Agent/Tunnel 等既有 ACL 下发
	rdpGrants, err := loadValidDesktopRDPPermissions(ctx)
	if err != nil {
		logger.Warnf("加载 Desktop RDP 临时授权失败，本轮跳过 RDP ACL 规则: %v", err)
		rdpGrants = nil
	}
	var rdpACLRules []ACLRule
	for _, perm := range rdpGrants {
		srcTag := fmt.Sprintf("tag:client-%s", perm.GranteeUser.Name)
		dstTag := fmt.Sprintf("tag:rdp-node-%d", perm.TargetNodeID)
		usedTags[srcTag] = true
		usedTags[dstTag] = true
		policy.TagOwners[srcTag] = []string{}
		policy.TagOwners[dstTag] = []string{}
		rdpACLRules = append(rdpACLRules, ACLRule{
			Action: "accept",
			Src:    []string{srcTag},
			Dst:    []string{fmt.Sprintf("%s:3389", dstTag)},
		})
	}
	policy.ACLs = append(policy.ACLs, appendUniqueJSON(nil, rdpACLRules)...)

	// 生成 SSH 规则
	sshRules, err := s.generateSSHRules(ctx, usedTags)
	if err != nil {
		logger.Warnf("生成 SSH 规则失败: %v", err)
	} else {
		policy.SSH = sshRules
	}
	sshACLRules, err := s.generateSSHTCPACLRules(ctx, usedTags)
	if err != nil {
		return nil, err
	}
	policy.ACLs = append(policy.ACLs, sshACLRules...)

	return policy, nil
}

// loadValidDesktopRDPPermissions 查询当前有效、未到期、机主允许共享且未熔断的同租户 Desktop RDP 授权
func loadValidDesktopRDPPermissions(ctx context.Context) ([]model.AclDesktopRDPPermission, error) {
	if db.DB == nil || !db.DB.Migrator().HasTable(&model.AclDesktopRDPPermission{}) {
		return nil, nil
	}
	now := time.Now()
	var perms []model.AclDesktopRDPPermission
	if err := db.DB.WithContext(ctx).
		Preload("TargetNode").
		Preload("TargetNode.User").
		Preload("GranteeUser").
		Where("enabled = ? AND revoked_at IS NULL AND expires_at > ?", true, now).
		Find(&perms).Error; err != nil {
		return nil, fmt.Errorf("查询 Desktop RDP 临时授权失败: %w", err)
	}
	valid := make([]model.AclDesktopRDPPermission, 0, len(perms))
	for _, perm := range perms {
		if perm.TargetNode == nil || perm.TargetNode.Type != model.NodeTypeDesktop {
			continue
		}
		if perm.TargetNode.User == nil || !perm.TargetNode.User.Enabled {
			continue
		}
		if perm.GranteeUser == nil || !perm.GranteeUser.Enabled || perm.GranteeUser.Role != model.UserRoleClient {
			continue
		}
		if !perm.TargetNode.RDPAllowShare || perm.TargetNode.RDPAdminDisabled {
			continue
		}
		if model.NormalizeDesktopRDPMode(perm.TargetNode.RDPMode) == model.DesktopRDPModeDisabled {
			continue
		}
		ownerUserID := perm.OwnerUserID
		if ownerUserID == 0 {
			ownerUserID = perm.TargetNode.UserID
		}
		if !hasActiveSharedTenantForRDP(ctx, perm.TenantID, ownerUserID, perm.GranteeUserID, now) {
			continue
		}
		valid = append(valid, perm)
	}
	return valid, nil
}

func hasActiveSharedTenantForRDP(ctx context.Context, tenantID string, ownerUserID, granteeUserID uint64, now time.Time) bool {
	if ownerUserID == 0 || granteeUserID == 0 {
		return false
	}
	if !db.DB.Migrator().HasTable(&model.TenantMembership{}) {
		return false
	}
	if tenantID != "" {
		if db.DB.Migrator().HasTable(&model.Tenant{}) {
			var tenant model.Tenant
			if err := db.DB.WithContext(ctx).First(&tenant, "id = ? AND status = ?", tenantID, model.TenantStatusActive).Error; err != nil {
				return false
			}
		}
		var count int64
		if err := db.DB.WithContext(ctx).Model(&model.TenantMembership{}).
			Where("tenant_id = ? AND user_id IN ? AND enabled = ? AND deleted_at IS NULL AND (expires_at IS NULL OR expires_at > ?)",
				tenantID, []uint64{ownerUserID, granteeUserID}, true, now).
			Distinct("user_id").
			Count(&count).Error; err != nil {
			return false
		}
		return count == 2
	}
	var count int64
	if err := db.DB.WithContext(ctx).Table("tenant_membership AS tm1").
		Joins("JOIN tenant_membership AS tm2 ON tm1.tenant_id = tm2.tenant_id").
		Where("tm1.user_id = ? AND tm1.enabled = ? AND tm1.deleted_at IS NULL AND (tm1.expires_at IS NULL OR tm1.expires_at > ?)", ownerUserID, true, now).
		Where("tm2.user_id = ? AND tm2.enabled = ? AND tm2.deleted_at IS NULL AND (tm2.expires_at IS NULL OR tm2.expires_at > ?)", granteeUserID, true, now).
		Count(&count).Error; err != nil {
		return false
	}
	return count > 0
}

// ExpireDesktopRDPPermissions 扫描并回收已过期的 Desktop RDP 临时授权，返回本次回收数量
func (s *ACLSyncService) ExpireDesktopRDPPermissions(ctx context.Context) (int, error) {
	if db.DB == nil || !db.DB.Migrator().HasTable(&model.AclDesktopRDPPermission{}) {
		return 0, nil
	}
	now := time.Now()
	var expired []model.AclDesktopRDPPermission
	if err := db.DB.WithContext(ctx).
		Where("enabled = ? AND expires_at <= ?", true, now).
		Find(&expired).Error; err != nil {
		return 0, fmt.Errorf("查询已过期 Desktop RDP 授权失败: %w", err)
	}
	if len(expired) == 0 {
		return 0, nil
	}

	ids := make([]uint64, 0, len(expired))
	for _, perm := range expired {
		ids = append(ids, perm.ID)
	}
	if err := db.DB.WithContext(ctx).Model(&model.AclDesktopRDPPermission{}).
		Where("id IN ? AND enabled = ?", ids, true).
		Updates(map[string]any{
			"enabled":       false,
			"revoked_at":    &now,
			"revoke_reason": "授权已到期",
		}).Error; err != nil {
		return 0, fmt.Errorf("更新已过期 Desktop RDP 授权状态失败: %w", err)
	}

	if s.onRDPGrantExpired != nil {
		for _, perm := range expired {
			s.onRDPGrantExpired(perm.TargetNodeID, perm.OwnerUserID, perm.GranteeUserID)
		}
	}
	return len(expired), nil
}

// extractPort 从地址中提取端口号
func extractPort(addr string) string {
	if addr == "" {
		return "*"
	}
	for i := len(addr) - 1; i >= 0; i-- {
		if addr[i] == ':' {
			return addr[i+1:]
		}
	}
	return addr
}

// StartPeriodicSync 启动定时全量同步与 Desktop RDP 临时授权到期回收
func (s *ACLSyncService) StartPeriodicSync(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	expiryTicker := time.NewTicker(1 * time.Minute)
	defer expiryTicker.Stop()

	logger.Info("启动 ACL 定时同步任务，间隔 5 分钟（RDP 临时授权到期巡检 1 分钟）")

	if _, err := s.ExpireDesktopRDPPermissions(ctx); err != nil {
		logger.Warnf("初始清理过期 Desktop RDP 授权失败: %v", err)
	}

	if err := s.SyncAllNodeTags(ctx); err != nil {
		logger.Errorf("初始 Node Tag 同步失败: %v", err)
	}

	if err := s.SyncACL(ctx); err != nil {
		logger.Errorf("初始 ACL 同步失败: %v", err)
	}

	for {
		select {
		case <-ctx.Done():
			logger.Info("ACL 定时同步任务已停止")
			return
		case <-expiryTicker.C:
			expiredCount, err := s.ExpireDesktopRDPPermissions(ctx)
			if err != nil {
				logger.Warnf("巡检清理过期 Desktop RDP 授权失败: %v", err)
			} else if expiredCount > 0 {
				logger.Infof("已回收 %d 条到期 Desktop RDP 临时授权，立即同步 Tag/ACL", expiredCount)
				if err := s.FullSync(ctx); err != nil {
					logger.Warnf("回收过期 Desktop RDP 授权后同步 ACL 失败: %v", err)
				}
			}
		case <-ticker.C:
			logger.Debug("执行定时 ACL 全量同步")
			if _, err := s.ExpireDesktopRDPPermissions(ctx); err != nil {
				logger.Warnf("定时清理过期 Desktop RDP 授权失败: %v", err)
			}
			if err := s.SyncAllNodeTags(ctx); err != nil {
				logger.Errorf("定时 Node Tag 同步失败: %v", err)
			}
			if err := s.SyncACL(ctx); err != nil {
				logger.Errorf("定时 ACL 同步失败: %v", err)
			}
		}
	}
}

// hsNodeInfo 是 SyncAllNodeTags 使用的 Headscale 节点精简视图
type hsNodeInfo struct {
	HeadscaleNodeID uint64
	GivenName       string
	IP              string
	Tags            []string
	Online          bool
}

// preferOnlineNewest 在候选中选出在线优先、ID 最大的节点
func preferOnlineNewest(hsNodes []hsNodeInfo, filter func(*hsNodeInfo) bool) *hsNodeInfo {
	var picked *hsNodeInfo
	for i := range hsNodes {
		c := &hsNodes[i]
		if filter != nil && !filter(c) {
			continue
		}
		if picked == nil || (c.Online && !picked.Online) ||
			(c.Online == picked.Online && c.HeadscaleNodeID > picked.HeadscaleNodeID) {
			picked = c
		}
	}
	return picked
}

// matchHeadscaleNode 为 node 表中的一条记录匹配对应的 Headscale 节点。
//
// 普通节点：先按 HeadscaleNodeID 精确匹配，再按 IP 精确匹配，最后按 GivenName 精确匹配（在线优先、ID 最新）。
// tunnelAccount=true：仅用于持有有效 Tunnel Token、且只有一条设备记录的服务账号。
// Tunnel Pod 每次重建都会注册新节点，Headscale 会给 GivenName 加随机后缀，旧 IP
// 指向已离线的旧节点，因此直接取该账号下在线优先、ID 最新的节点。
func matchHeadscaleNode(dbNode *model.Node, hsNodes []hsNodeInfo, tunnelAccount bool) *hsNodeInfo {
	if tunnelAccount {
		return preferOnlineNewest(hsNodes, nil)
	}
	// 仅 Desktop 优先按已绑定 HeadscaleNodeID 匹配（断连后 IP 已清空）；
	// Agent 保持原有「IP → GivenName」顺序，避免重注册后陈旧 ID 命中离线旧节点导致标签/IP 错挂。
	if dbNode.Type == model.NodeTypeDesktop && dbNode.HeadscaleNodeID != 0 {
		for i := range hsNodes {
			if hsNodes[i].HeadscaleNodeID == dbNode.HeadscaleNodeID {
				return &hsNodes[i]
			}
		}
	}
	if dbNode.IP != "" {
		for i := range hsNodes {
			if hsNodes[i].IP == dbNode.IP {
				return &hsNodes[i]
			}
		}
	}
	return preferOnlineNewest(hsNodes, func(c *hsNodeInfo) bool { return c.GivenName == dbNode.Name })
}

// SyncAllNodeTags 同步所有 Node 的 Tag
func (s *ACLSyncService) SyncAllNodeTags(ctx context.Context) error {
	logger.Info("开始同步所有 Node 的 Tag")

	userNodesMap := make(map[string][]hsNodeInfo)

	if s.refresher != nil {
		snapshot := s.refresher.LoadSnapshot()
		// 启动时快照仍是 version=0 的空占位，不能当作「Headscale 中没有节点」处理，
		// 否则会把全部 node 记录的 IP / headscale_node_id 清空。
		if snapshot.Version == 0 {
			refreshed, err := s.refresher.RefreshNow(ctx)
			if err != nil || refreshed == nil || refreshed.Version == 0 {
				logger.Warnf("Headscale 节点快照未就绪，跳过本轮 Node Tag 同步（不修改任何节点）: %v", err)
				return fmt.Errorf("headscale node snapshot not ready: %v", err)
			}
			snapshot = refreshed
		}
		for _, view := range snapshot.ByID {
			if view.User != "" {
				ip := ""
				if len(view.IPAddresses) > 0 {
					ip = view.IPAddresses[0]
				}
				userNodesMap[view.User] = append(userNodesMap[view.User], hsNodeInfo{
					HeadscaleNodeID: view.ID,
					GivenName:       view.GivenName,
					IP:              ip,
					Tags:            view.ForcedTags,
					Online:          view.Online,
				})
			}
		}
	} else {
		nodes, err := s.client.ListNodes(ctx)
		if err != nil {
			logger.Warnf("获取 Headscale Node 列表失败: %v", err)
			return err
		}
		for _, node := range nodes {
			if node.User != nil {
				ip := ""
				if len(node.IpAddresses) > 0 {
					ip = node.IpAddresses[0]
				}
				userNodesMap[node.User.Name] = append(userNodesMap[node.User.Name], hsNodeInfo{
					HeadscaleNodeID: node.Id,
					GivenName:       node.GivenName,
					IP:              ip,
					Tags:            node.ForcedTags,
					Online:          node.Online,
				})
			}
		}
	}

	if len(userNodesMap) == 0 {
		logger.Warnf("Headscale 节点列表为空，跳过本轮 Node Tag 同步以避免误清空节点 IP")
		return nil
	}

	// 同步所有 Node 的 Tag（Agent 模式节点）
	var dbNodes []model.Node
	db.DB.WithContext(ctx).Preload("User").Find(&dbNodes)
	logger.Infof("找到 %d 个 Agent Node", len(dbNodes))

	// 记录已处理的 Headscale Node ID，避免重复处理
	processedNodeIDs := make(map[uint64]bool)

	// Tunnel 服务账号：持有有效 Tunnel Token，且 node 表中只有一条记录
	tunnelUserIDs := make(map[uint64]bool)
	var tunnelTokens []model.DeployToken
	if err := db.DB.WithContext(ctx).Scopes(model.ActiveTunnelTokenScope).Select("user_id").Find(&tunnelTokens).Error; err != nil {
		logger.Warnf("查询 Tunnel DeployToken 失败，跳过 Tunnel 账号兜底匹配: %v", err)
	} else {
		for _, t := range tunnelTokens {
			tunnelUserIDs[t.UserID] = true
		}
	}
	nodeCountByUser := make(map[uint64]int)
	for _, n := range dbNodes {
		nodeCountByUser[n.UserID]++
	}

	// 计算当前存在有效跨用户临时授权的 Desktop Node 集合（仅对应设备自身挂载 tag:rdp-node-<node_id>）
	rdpSharedNodeIDs := make(map[uint64]bool)
	if validRDPGrants, err := loadValidDesktopRDPPermissions(ctx); err != nil {
		logger.Warnf("查询有效 Desktop RDP 授权失败，跳过设备级 RDP 标签挂载: %v", err)
	} else {
		for _, perm := range validRDPGrants {
			rdpSharedNodeIDs[perm.TargetNodeID] = true
		}
	}

	for _, dbNode := range dbNodes {
		if dbNode.User == nil {
			continue
		}

		// 通过 User 名称查找 Headscale Node 列表
		userName := fmt.Sprintf("%s-%s", dbNode.User.Role, dbNode.User.Name)
		hsNodes, found := userNodesMap[userName]

		if !found || len(hsNodes) == 0 {
			logger.Warnf("Node %s 在 Headscale 中没有对应的 Node (User: %s)", dbNode.Name, userName)
			// 清空离线设备的 IP 和 HeadscaleNodeID
			if dbNode.HeadscaleNodeID != 0 || dbNode.IP != "" {
				dbNode.HeadscaleNodeID = 0
				dbNode.IP = ""
				if err := db.DB.WithContext(ctx).Save(&dbNode).Error; err != nil {
					logger.Warnf("清空 Node %s IP 失败: %v", dbNode.Name, err)
				} else {
					logger.Infof("Node %s 在 Headscale 中不存在，已清空 IP", dbNode.Name)
				}
			}
			continue
		}

		// 在同一 User 的多个 Headscale Node 中按设备精确匹配；Tunnel 服务账号走兜底
		tunnelAccount := tunnelUserIDs[dbNode.UserID] && nodeCountByUser[dbNode.UserID] == 1
		nodeInfo := matchHeadscaleNode(&dbNode, hsNodes, tunnelAccount)

		if nodeInfo == nil {
			logger.Warnf("Node %s 在 Headscale User %s 下未找到匹配的 Node（共 %d 个 Node）", dbNode.Name, userName, len(hsNodes))
			// 未找到匹配设备，清空 IP 和 HeadscaleNodeID
			if dbNode.HeadscaleNodeID != 0 || dbNode.IP != "" {
				dbNode.HeadscaleNodeID = 0
				dbNode.IP = ""
				if err := db.DB.WithContext(ctx).Save(&dbNode).Error; err != nil {
					logger.Warnf("清空 Node %s IP 失败: %v", dbNode.Name, err)
				} else {
					logger.Infof("Node %s 未匹配到 Headscale Node，已清空 IP", dbNode.Name)
				}
			}
			continue
		}

		// 用户匹配 + 设备名匹配，更新 HeadscaleNodeID 和 IP
		if dbNode.HeadscaleNodeID != nodeInfo.HeadscaleNodeID || dbNode.IP != nodeInfo.IP {
			dbNode.HeadscaleNodeID = nodeInfo.HeadscaleNodeID
			dbNode.IP = nodeInfo.IP
			if err := db.DB.WithContext(ctx).Save(&dbNode).Error; err != nil {
				logger.Warnf("更新 Node %s 失败: %v", dbNode.Name, err)
			} else {
				logger.Infof("Node %s IP 已更新: %s", dbNode.Name, nodeInfo.IP)
			}
		}

		// 构建期望的 Tag 列表
		expectedTags := []string{
			fmt.Sprintf("tag:%s-%s", dbNode.User.Role, dbNode.User.Name),
		}

		// 查询用户所属的分组
		var groupMembers []model.GroupMember
		db.DB.WithContext(ctx).Preload("Group").Where("user_id = ?", dbNode.UserID).Find(&groupMembers)
		for _, gm := range groupMembers {
			if gm.Group != nil {
				expectedTags = append(expectedTags, fmt.Sprintf("tag:group-%s", gm.Group.Name))
			}
		}

		// 若该 Desktop 设备存在有效跨用户临时授权，仅对该单设备追加设备级标签
		if dbNode.Type == model.NodeTypeDesktop && rdpSharedNodeIDs[dbNode.ID] {
			expectedTags = append(expectedTags, fmt.Sprintf("tag:rdp-node-%d", dbNode.ID))
		}

		// 检查是否需要更新
		if !tagsEqual(nodeInfo.Tags, expectedTags) {
			if err := s.applyNodeTags(ctx, nodeInfo.HeadscaleNodeID, expectedTags); err != nil {
				logger.Warnf("设置 Node %s Tag 失败: %v", dbNode.Name, err)
			} else {
				logger.Infof("Node %s Tag 已同步: %v", dbNode.Name, expectedTags)
			}
		}

		processedNodeIDs[nodeInfo.HeadscaleNodeID] = true
	}

	// 同步 Client 模式节点的 Tag
	// Client 节点不在 node 表中，但在 Headscale 中有对应的节点
	// 需要根据 Headscale User 名称（client-xxx）来设置标签
	var clientUsers []model.User
	if err := db.DB.WithContext(ctx).Where("role = ?", model.UserRoleClient).Find(&clientUsers).Error; err != nil {
		logger.Warnf("查询 Client 用户失败: %v", err)
	} else {
		logger.Infof("找到 %d 个 Client 用户", len(clientUsers))

		// 调试：输出 userNodesMap 中所有 User 名称
		logger.Debugf("userNodesMap 中的所有 User 名称:")
		for userName := range userNodesMap {
			logger.Debugf("  - %s (%d 个 Node)", userName, len(userNodesMap[userName]))
		}

		for _, user := range clientUsers {
			userName := fmt.Sprintf("client-%s", user.Name)
			logger.Debugf("查找 Client 用户: %s", userName)
			hsNodes, found := userNodesMap[userName]
			if !found || len(hsNodes) == 0 {
				logger.Warnf("Client 用户 %s 在 Headscale 中没有对应的 Node", userName)
				continue
			}
			logger.Infof("Client 用户 %s 在 Headscale 中有 %d 个 Node", userName, len(hsNodes))

			// 构建期望的 Tag 列表
			expectedTags := []string{
				fmt.Sprintf("tag:client-%s", user.Name),
			}

			// 查询用户所属的分组
			var groupMembers []model.GroupMember
			db.DB.WithContext(ctx).Preload("Group").Where("user_id = ?", user.ID).Find(&groupMembers)
			for _, gm := range groupMembers {
				if gm.Group != nil {
					expectedTags = append(expectedTags, fmt.Sprintf("tag:group-%s", gm.Group.Name))
				}
			}

			// 为该 Client User 的所有 Headscale Node 设置标签
			for _, nodeInfo := range hsNodes {
				logger.Debugf("处理 Client Node: %s (ID: %d, IP: %s, 当前 Tags: %v)",
					nodeInfo.GivenName, nodeInfo.HeadscaleNodeID, nodeInfo.IP, nodeInfo.Tags)

				// 跳过已处理的节点（避免重复处理）
				if processedNodeIDs[nodeInfo.HeadscaleNodeID] {
					logger.Debugf("Client Node %s 已被处理，跳过", nodeInfo.GivenName)
					continue
				}

				// 检查是否需要更新
				logger.Debugf("期望 Tags: %v, 当前 Tags: %v, 是否相等: %v",
					expectedTags, nodeInfo.Tags, tagsEqual(nodeInfo.Tags, expectedTags))

				if !tagsEqual(nodeInfo.Tags, expectedTags) {
					if err := s.applyNodeTags(ctx, nodeInfo.HeadscaleNodeID, expectedTags); err != nil {
						logger.Warnf("设置 Client Node %s (User: %s) Tag 失败: %v", nodeInfo.GivenName, userName, err)
					} else {
						logger.Infof("Client Node %s (User: %s) Tag 已同步: %v", nodeInfo.GivenName, userName, expectedTags)
					}
				} else {
					logger.Debugf("Client Node %s Tag 已是最新，无需更新", nodeInfo.GivenName)
				}

				processedNodeIDs[nodeInfo.HeadscaleNodeID] = true
			}
		}
	}

	logger.Info("Node Tag 同步完成")
	return nil
}

// tagsEqual 比较两个 Tag 列表是否相等
func tagsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	aMap := make(map[string]bool)
	for _, t := range a {
		aMap[t] = true
	}
	for _, t := range b {
		if !aMap[t] {
			return false
		}
	}
	return true
}

// generateSSHRules 根据数据库配置生成 SSH 规则
func (s *ACLSyncService) generateSSHRules(ctx context.Context, usedTags map[string]bool) ([]SSHRule, error) {
	var rules []SSHRule

	// 1. SSH 用户授权
	var userPerms []model.AclSSHUserPermission
	if err := db.DB.WithContext(ctx).Preload("TargetUser").Preload("User").Where("enabled = ?", true).Find(&userPerms).Error; err != nil {
		return nil, fmt.Errorf("查询 SSH 用户授权失败: %w", err)
	}

	for _, perm := range userPerms {
		if perm.TargetUser == nil || perm.User == nil {
			continue
		}

		srcTag := fmt.Sprintf("tag:%s-%s", perm.User.Role, perm.User.Name)
		dstTag := fmt.Sprintf("tag:%s-%s", perm.TargetUser.Role, perm.TargetUser.Name)
		usedTags[srcTag] = true
		usedTags[dstTag] = true

		users := parseSSHUsers(perm.SSHUsers)
		if len(users) == 0 {
			continue
		}

		rule := SSHRule{
			Action: "accept",
			Src:    []string{srcTag},
			Dst:    []string{dstTag},
			Users:  users,
		}
		rules = append(rules, rule)
	}

	// 2. SSH 分组授权
	var groupPerms []model.AclSSHGroupPermission
	if err := db.DB.WithContext(ctx).Preload("TargetUser").Preload("Group").Where("enabled = ?", true).Find(&groupPerms).Error; err != nil {
		return nil, fmt.Errorf("查询 SSH 分组授权失败: %w", err)
	}

	for _, perm := range groupPerms {
		if perm.TargetUser == nil || perm.Group == nil {
			continue
		}

		srcTag := fmt.Sprintf("tag:group-%s", perm.Group.Name)
		dstTag := fmt.Sprintf("tag:%s-%s", perm.TargetUser.Role, perm.TargetUser.Name)
		usedTags[srcTag] = true
		usedTags[dstTag] = true

		users := parseSSHUsers(perm.SSHUsers)
		if len(users) == 0 {
			continue
		}

		rule := SSHRule{
			Action: "accept",
			Src:    []string{srcTag},
			Dst:    []string{dstTag},
			Users:  users,
		}
		rules = append(rules, rule)
	}

	unifiedAccesses, err := generateUnifiedHostSSHAccesses(ctx)
	if err != nil {
		return nil, err
	}
	for _, access := range unifiedAccesses {
		if len(access.SSHUsers) == 0 {
			continue
		}
		usedTags[access.SrcTag] = true
		usedTags[access.DstTag] = true
		rules = append(rules, SSHRule{
			Action: "accept",
			Src:    []string{access.SrcTag},
			Dst:    []string{access.DstTag},
			Users:  access.SSHUsers,
		})
	}

	// 3. 同用户 Client SSH 互访规则
	// Client 用户（如 CloudIDE）的多个节点之间可以 SSH 互访，无需 ssh_enabled 开关
	var clientUsers []model.User
	if err := db.DB.WithContext(ctx).Where("role = ?", model.UserRoleClient).Find(&clientUsers).Error; err != nil {
		logger.Warnf("查询 Client 用户失败: %v", err)
	} else {
		for _, user := range clientUsers {
			tagName := fmt.Sprintf("tag:client-%s", user.Name)
			usedTags[tagName] = true

			// 解析 deploy token 中配置的 SSH 用户名列表
			sshUsers := s.getClientSSHUsers(ctx, user.ID)
			if len(sshUsers) == 0 {
				sshUsers = []string{"root"} // 默认允许 root
			}

			rule := SSHRule{
				Action: "accept",
				Src:    []string{tagName},
				Dst:    []string{tagName},
				Users:  sshUsers,
			}
			rules = append(rules, rule)
		}
	}

	rules = appendUniqueJSON(nil, rules)
	logger.Infof("生成 %d 条 SSH 规则", len(rules))
	return rules, nil
}

// generateSSHTCPACLRules 为普通 TCP SSH 连接生成端口 ACL。
// Tailscale SSH 使用 policy.ssh，Agent 自定义 SSH 端口则通过 tsnet TCP 转发，需要同时放行 ACL 端口。
func (s *ACLSyncService) generateSSHTCPACLRules(ctx context.Context, usedTags map[string]bool) ([]ACLRule, error) {
	var rules []ACLRule

	var userPerms []model.AclSSHUserPermission
	if err := db.DB.WithContext(ctx).Preload("TargetUser").Preload("User").Where("enabled = ?", true).Find(&userPerms).Error; err != nil {
		return nil, fmt.Errorf("查询 SSH 用户授权端口失败: %w", err)
	}
	for _, perm := range userPerms {
		if perm.TargetUser == nil || perm.User == nil || len(parseSSHUsers(perm.SSHUsers)) == 0 {
			continue
		}
		srcTag := fmt.Sprintf("tag:%s-%s", perm.User.Role, perm.User.Name)
		dstTag := fmt.Sprintf("tag:%s-%s", perm.TargetUser.Role, perm.TargetUser.Name)
		usedTags[srcTag] = true
		usedTags[dstTag] = true
		rules = append(rules, sshTCPACLRulesForTarget(ctx, srcTag, dstTag, perm.TargetUserID)...)
	}

	var groupPerms []model.AclSSHGroupPermission
	if err := db.DB.WithContext(ctx).Preload("TargetUser").Preload("Group").Where("enabled = ?", true).Find(&groupPerms).Error; err != nil {
		return nil, fmt.Errorf("查询 SSH 分组授权端口失败: %w", err)
	}
	for _, perm := range groupPerms {
		if perm.TargetUser == nil || perm.Group == nil || len(parseSSHUsers(perm.SSHUsers)) == 0 {
			continue
		}
		srcTag := fmt.Sprintf("tag:group-%s", perm.Group.Name)
		dstTag := fmt.Sprintf("tag:%s-%s", perm.TargetUser.Role, perm.TargetUser.Name)
		usedTags[srcTag] = true
		usedTags[dstTag] = true
		rules = append(rules, sshTCPACLRulesForTarget(ctx, srcTag, dstTag, perm.TargetUserID)...)
	}

	unifiedAccesses, err := generateUnifiedHostSSHAccesses(ctx)
	if err != nil {
		return nil, err
	}
	for _, access := range unifiedAccesses {
		if access.TargetPort <= 0 {
			continue
		}
		usedTags[access.SrcTag] = true
		usedTags[access.DstTag] = true
		rules = append(rules, ACLRule{
			Action: "accept",
			Src:    []string{access.SrcTag},
			Dst:    []string{fmt.Sprintf("%s:%d", access.DstTag, access.TargetPort)},
		})
	}

	return appendUniqueJSON(nil, rules), nil
}

func generateUnifiedHostSSHAccesses(ctx context.Context) ([]unifiedHostSSHAccess, error) {
	now := time.Now().UTC()
	var grants []model.AccessGrant
	if err := db.DB.WithContext(ctx).
		Where("status = ? AND datetime(valid_from) <= datetime(?) AND datetime(expires_at) > datetime(?)", "enabled", now, now).
		Find(&grants).Error; err != nil {
		return nil, fmt.Errorf("查询统一 SSH 资源授权失败: %w", err)
	}

	resourceIDs := make([]string, 0, len(grants))
	seenResourceIDs := make(map[string]struct{}, len(grants))
	for _, grant := range grants {
		if !accessGrantAllowsShell(grant) {
			continue
		}
		if _, exists := seenResourceIDs[grant.ResourceID]; exists {
			continue
		}
		seenResourceIDs[grant.ResourceID] = struct{}{}
		resourceIDs = append(resourceIDs, grant.ResourceID)
	}
	if len(resourceIDs) == 0 {
		return nil, nil
	}

	var resources []model.Resource
	if err := db.DB.WithContext(ctx).
		Where("id IN ? AND type = ? AND state IN ?", resourceIDs, model.ResourceTypeHostSSH,
			[]model.ResourceState{model.ResourceStateAvailable, model.ResourceStateDegraded}).
		Find(&resources).Error; err != nil {
		return nil, fmt.Errorf("查询统一 HostSSH 资源失败: %w", err)
	}
	resourcesByID := make(map[string]model.Resource, len(resources))
	nodeIDs := make([]uint64, 0, len(resources))
	nodeIDStrings := make([]string, 0, len(resources))
	for _, resource := range resources {
		if resource.AgentNodeID == 0 {
			continue
		}
		resourcesByID[resource.ID] = resource
		nodeIDs = append(nodeIDs, resource.AgentNodeID)
		nodeIDStrings = append(nodeIDStrings, strconv.FormatUint(resource.AgentNodeID, 10))
	}
	if len(nodeIDs) == 0 {
		return nil, nil
	}

	var domains []model.DomainRegistry
	if err := db.DB.WithContext(ctx).
		Where("type = ? AND status = ?", model.DomainTypeSSH, model.DomainStatusOnline).
		Where("(resource_kind = ? AND resource_id IN ?) OR node_id IN ?", model.DomainResourceNode, nodeIDStrings, nodeIDs).
		Order("domain ASC").
		Find(&domains).Error; err != nil {
		return nil, fmt.Errorf("查询统一 HostSSH 域名失败: %w", err)
	}
	domainsByNodeID := make(map[uint64][]model.DomainRegistry, len(domains))
	domainsByResourceID := make(map[string][]model.DomainRegistry, len(domains))
	for _, domain := range domains {
		if domain.NodeID != 0 {
			domainsByNodeID[domain.NodeID] = append(domainsByNodeID[domain.NodeID], domain)
		}
		if domain.ResourceID != "" {
			domainsByResourceID[domain.ResourceID] = append(domainsByResourceID[domain.ResourceID], domain)
		}
	}

	accesses := make([]unifiedHostSSHAccess, 0, len(grants))
	for _, grant := range grants {
		if !accessGrantAllowsShell(grant) {
			continue
		}
		resource, ok := resourcesByID[grant.ResourceID]
		if !ok {
			continue
		}
		srcTag, ok := accessGrantSourceTag(ctx, grant, now)
		if !ok {
			continue
		}
		resourceDomains := appendDomainsForNode(nil, domainsByNodeID[resource.AgentNodeID], domainsByResourceID[strconv.FormatUint(resource.AgentNodeID, 10)])
		for _, domain := range resourceDomains {
			targetUser, ok := loadACLUser(ctx, domain.UserID)
			if !ok {
				continue
			}
			sshUsers := parseSSHUsers(domain.SshUsers)
			if len(sshUsers) == 0 {
				continue
			}
			targetPort := domain.TargetPort
			if targetPort <= 0 {
				targetPort = 22
			}
			accesses = append(accesses, unifiedHostSSHAccess{
				SrcTag:     srcTag,
				DstTag:     aclUserTag(targetUser),
				TargetPort: targetPort,
				SSHUsers:   sshUsers,
			})
		}
	}

	return appendUniqueJSON(nil, accesses), nil
}

func accessGrantAllowsShell(grant model.AccessGrant) bool {
	var actions []string
	if err := json.Unmarshal([]byte(grant.Actions), &actions); err != nil {
		logger.Warnf("解析 AccessGrant actions 失败: grant_id=%s err=%v", grant.ID, err)
		return false
	}
	for _, action := range actions {
		if action == "shell" {
			return true
		}
	}
	return false
}

func accessGrantSourceTag(ctx context.Context, grant model.AccessGrant, now time.Time) (string, bool) {
	switch grant.SubjectType {
	case "user":
		if grant.SubjectUserID == 0 {
			return "", false
		}
		var user model.User
		err := db.DB.WithContext(ctx).
			Joins("JOIN tenant_membership ON tenant_membership.user_id = user.id AND tenant_membership.tenant_id = ?", grant.TenantID).
			Where("tenant_membership.enabled = ? AND tenant_membership.deleted_at IS NULL AND (tenant_membership.expires_at IS NULL OR tenant_membership.expires_at > ?)", true, now).
			Where("user.id = ? AND user.enabled = ?", grant.SubjectUserID, true).
			First(&user).Error
		if err != nil {
			return "", false
		}
		return aclUserTag(user), true
	case "group":
		if grant.SubjectGroupID == nil {
			return "", false
		}
		var group model.Group
		if err := db.DB.WithContext(ctx).Where("id = ? AND tenant_id = ?", *grant.SubjectGroupID, grant.TenantID).First(&group).Error; err != nil {
			return "", false
		}
		return aclGroupTag(group), true
	default:
		return "", false
	}
}

func appendDomainsForNode(dst []model.DomainRegistry, groups ...[]model.DomainRegistry) []model.DomainRegistry {
	seen := make(map[int64]struct{}, len(dst))
	for _, domain := range dst {
		seen[domain.ID] = struct{}{}
	}
	for _, group := range groups {
		for _, domain := range group {
			if _, exists := seen[domain.ID]; exists {
				continue
			}
			seen[domain.ID] = struct{}{}
			dst = append(dst, domain)
		}
	}
	return dst
}

func loadACLUser(ctx context.Context, userID uint64) (model.User, bool) {
	var user model.User
	if err := db.DB.WithContext(ctx).First(&user, "id = ?", userID).Error; err != nil {
		return model.User{}, false
	}
	return user, true
}

func aclUserTag(user model.User) string {
	return fmt.Sprintf("tag:%s-%s", user.Role, user.Name)
}

func aclGroupTag(group model.Group) string {
	return fmt.Sprintf("tag:group-%s", group.Name)
}

func sshTCPACLRulesForTarget(ctx context.Context, srcTag, dstTag string, targetUserID uint64) []ACLRule {
	ports := sshTCPPortsForTarget(ctx, targetUserID)
	rules := make([]ACLRule, 0, len(ports))
	for _, port := range ports {
		rules = append(rules, ACLRule{
			Action: "accept",
			Src:    []string{srcTag},
			Dst:    []string{fmt.Sprintf("%s:%d", dstTag, port)},
		})
	}
	return rules
}

func sshTCPPortsForTarget(ctx context.Context, targetUserID uint64) []int {
	var domains []model.DomainRegistry
	if err := db.DB.WithContext(ctx).
		Where("user_id = ? AND type = ? AND target_port > 0", targetUserID, model.DomainTypeSSH).
		Find(&domains).Error; err != nil {
		logger.Warnf("查询 SSH 域名端口失败: target_user_id=%d err=%v", targetUserID, err)
		return []int{22}
	}

	seen := map[int]bool{}
	ports := make([]int, 0, len(domains))
	for _, domain := range domains {
		if seen[domain.TargetPort] {
			continue
		}
		seen[domain.TargetPort] = true
		ports = append(ports, domain.TargetPort)
	}
	if len(ports) == 0 {
		ports = append(ports, 22)
	}
	sort.Ints(ports)
	return ports
}

// getClientSSHUsers 获取 Client 用户的 SSH 用户名列表（从 deploy token 中读取）
func (s *ACLSyncService) getClientSSHUsers(ctx context.Context, userID uint64) []string {
	var tokens []model.DeployToken
	db.DB.WithContext(ctx).Where("user_id = ? AND ssh_enabled = ? AND status != ?",
		userID, true, model.DeployTokenStatusRevoked).Find(&tokens)

	// 合并所有 token 的 SSH 用户名
	userSet := make(map[string]bool)
	for _, t := range tokens {
		users := parseSSHUsers(t.SSHUsers)
		for _, u := range users {
			userSet[u] = true
		}
	}

	if len(userSet) == 0 {
		return nil
	}

	result := make([]string, 0, len(userSet))
	for u := range userSet {
		result = append(result, u)
	}
	return result
}

// parseSSHUsers 解析 SSHUsers JSON 数组
func parseSSHUsers(jsonStr string) []string {
	if jsonStr == "" {
		return nil
	}

	var users []string
	if err := json.Unmarshal([]byte(jsonStr), &users); err != nil {
		logger.Warnf("解析 SSHUsers 失败: %v, 原始值: %s", err, jsonStr)
		return nil
	}

	return users
}
