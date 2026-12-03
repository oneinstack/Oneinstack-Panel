package server

import (
	"log"
	"oneinstack/app"
	bastionservice "oneinstack/internal/services/bastion"
	"oneinstack/internal/services/software"
)

// 用作启动后端持久化服务&初始化服务
func Start() {
	app.Viper()

	// 检查是否有用户，没有则自动创建admin用户
	initializeDefaultUser()

	go software.StartCatalogSync()

	// 初始化堡垒机模块（可选安装项）
	initializeBastion()
}

// initializeBastion 根据配置初始化堡垒机管理器
func initializeBastion() {
	cfg := app.ONE_CONFIG.Bastion
	if !cfg.Enabled {
		return
	}
	db := app.DB()
	if db == nil {
		log.Printf("堡垒机: 数据库未初始化，跳过")
		return
	}
	collector := bastionservice.NewSSHCollector(cfg.CollectTimeoutSeconds)
	manager, err := bastionservice.NewManager(
		db,
		collector,
		cfg.CollectTimeoutSeconds,
		cfg.MaxConcurrentCollects,
		cfg.RetentionDays,
		cfg.CollectSchedule,
		cfg.CleanupSchedule,
	)
	if err != nil {
		log.Printf("堡垒机: 初始化失败: %v", err)
		return
	}
	bastionservice.ConfigureDefault(manager)
	manager.Start()
	log.Printf("堡垒机: 模块已启用 (采集: %s, 保留: %d 天)", cfg.CollectSchedule, cfg.RetentionDays)
}

// initializeDefaultUser 初始化默认用户
func initializeDefaultUser() {
	hasUser, err := app.HasUsers()
	if err != nil {
		log.Printf("检查用户失败: %v", err)
		return
	}

	if !hasUser {
		if _, err := app.InitializeAdminAuto(); err != nil {
			log.Printf("创建默认admin用户失败: %v", err)
			return
		}
		log.Print("初始管理员已创建，请在本机执行 one default 获取一次性访问信息")
	}
}
