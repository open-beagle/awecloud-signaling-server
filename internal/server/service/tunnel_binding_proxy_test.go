package service

import (
	"context"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/open-beagle/awecloud-signaling-server/internal/server/model"
)

func TestQueryTunnelCandidateServicesIncludesEnabledProxyServices(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&model.User{}, &model.Node{}, &model.TechnicalResourceBinding{}, &model.TechnicalResource{}, &model.ProxyService{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}

	user := model.User{Name: "verdantflare-home-qnap", Alias: "home-qnap", Role: model.UserRoleAgent}
	if err := db.Create(&user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	node := model.Node{Name: "home-qnap-docker", UserID: user.ID, Type: model.NodeTypeAgent}
	if err := db.Create(&node).Error; err != nil {
		t.Fatalf("create node: %v", err)
	}

	enabledSvc := model.ProxyService{
		ID:         "11111111-1111-1111-1111-111111111111",
		Name:       "qnap-web",
		Alias:      "QNAP Web",
		UserID:     user.ID,
		SourceAddr: "100.64.0.7:18080",
		TargetAddr: "192.168.1.240:80",
		Enabled:    true,
	}
	disabledSvc := model.ProxyService{
		ID:         "22222222-2222-2222-2222-222222222222",
		Name:       "disabled-svc",
		UserID:     user.ID,
		SourceAddr: "100.64.0.7:18081",
		TargetAddr: "192.168.1.240:81",
		Enabled:    false,
	}
	if err := db.Create(&enabledSvc).Error; err != nil {
		t.Fatalf("create enabled proxy service: %v", err)
	}
	if err := db.Create(&disabledSvc).Error; err != nil {
		t.Fatalf("create disabled proxy service: %v", err)
	}

	candidates, err := QueryTunnelCandidateServices(context.Background(), db, "home-qnap-docker", time.Now())
	if err != nil {
		t.Fatalf("QueryTunnelCandidateServices: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("expected 1 candidate, got %d: %+v", len(candidates), candidates)
	}
	c := candidates[0]
	if c.ResourceID != "proxy:11111111-1111-1111-1111-111111111111" {
		t.Fatalf("unexpected ResourceID: %q", c.ResourceID)
	}
	if c.Namespace != "proxy" || c.ServiceName != "qnap-web" || c.PortNumber != 18080 || !c.Ready {
		t.Fatalf("unexpected candidate fields: %+v", c)
	}
	binding := TunnelServiceBinding{
		ResourceID:   c.ResourceID,
		Namespace:    c.Namespace,
		NamespaceUID: c.NamespaceUID,
		ServiceName:  c.ServiceName,
		ServiceUID:   c.ServiceUID,
		PortName:     c.PortName,
		PortNumber:   int32(c.PortNumber),
		Protocol:     c.Protocol,
		LocalPort:    18080,
	}
	if !binding.Complete() {
		t.Fatalf("expected proxy binding to satisfy Complete(): %+v", binding)
	}
}
