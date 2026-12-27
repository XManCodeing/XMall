package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/XManCodeing/XMall/internal/admincmd"
	"github.com/XManCodeing/XMall/internal/app"
	databasemigrations "github.com/XManCodeing/XMall/internal/bootstrap/database/migrations"
	"github.com/XManCodeing/XMall/internal/bootstrap/database/preview"
	"github.com/XManCodeing/XMall/internal/cache"
	"github.com/XManCodeing/XMall/internal/config"
	"github.com/XManCodeing/XMall/internal/constants"
	"github.com/XManCodeing/XMall/internal/logger"
	adminapplication "github.com/XManCodeing/XMall/internal/modules/identity/admin/application"
	adminstore "github.com/XManCodeing/XMall/internal/modules/identity/admin/infrastructure/gormstore"
	"github.com/XManCodeing/XMall/internal/platform/database/gormdb"
	"github.com/XManCodeing/XMall/internal/selfupdate"
	"github.com/XManCodeing/XMall/internal/shared/passwordpolicy"
	"github.com/XManCodeing/XMall/internal/version"
	"github.com/XManCodeing/XMall/internal/web"

	"github.com/gin-gonic/gin"
)

const (
	ansiReset = "\033[0m"
	ansiGreen = "\033[32m"
)

func main() {
	// admin 子命令短路：./xmall admin <subcommand>
	// 在 web 提示 / migrate / default admin / app.Run 之前处理，
	// 避免运维操作时打印一堆无关日志。
	if len(os.Args) >= 2 && os.Args[1] == "admin" {
		runAdminSubcommand(os.Args[2:])
		return
	}

	// 必须排在 config.Load 之前：回滚存在的意义就是新版本起不来，
	// 而起不来的原因很可能正是配置或数据库本身。
	if len(os.Args) >= 2 && os.Args[1] == "rollback" {
		runRollbackCommand(os.Args[2:])
		return
	}

	// 候选程序由持有升级锁的旧进程调用。所有预演和参数错误均在启动锁前退出。
	opts, code := dispatchServer(os.Args[1:], os.Stdout, os.Stderr, config.LoadForStartup)
	if opts == nil {
		os.Exit(code)
	}

	// 正常服务启动要尽可能早地与 CLI/HTTP 回滚争同一把跨进程锁。
	// 若回滚已经把磁盘二进制换回旧版本，当前这个已加载进内存的新进程必须
	// 在加载配置、连接数据库和执行迁移之前退出，等待 systemd 拉起旧版本。
	startupGuard, err := selfupdate.AcquireStartupGuard(version.Version)
	if err != nil {
		switch {
		case errors.Is(err, selfupdate.ErrStartupSuperseded):
			fmt.Fprintln(os.Stderr, "检测到当前版本已被回滚替换；本进程将在数据库迁移前退出")
			// 正常情况下这个标记会被本次启动消费掉，下一次拉起就是回滚后的版本。
			// 但安装目录不可写时删不掉它，同一句话会无限重复 —— 点名文件路径，
			// 让运维知道该删哪个，而不是对着一句「已被回滚替换」反复重启。
			if execPath, pathErr := selfupdate.ExecutablePath(); pathErr == nil {
				fmt.Fprintf(os.Stderr, "若本条反复出现（多见于安装目录不可写），删除该标记后重启：sudo rm -f %s\n",
					execPath+".rollback.json")
			}
		case errors.Is(err, selfupdate.ErrUpdateInProgress):
			fmt.Fprintf(os.Stderr, "另一个升级或回滚正在进行，本次启动已中止，请稍后重试: %v\n", err)
		default:
			fmt.Fprintf(os.Stderr, "无法可靠记录升级状态，已在数据库迁移前中止启动: %v\n", err)
			printUpdateStateRecoveryHint()
		}
		os.Exit(1)
	}
	defer startupGuard.Release()

	cfg, err := config.LoadForStartup()
	if err != nil {
		fmt.Fprintln(os.Stderr, "无法加载启动配置：", err)
		os.Exit(1)
	}
	logger.Init(cfg.Server.Mode, cfg.Log.ToLoggerOptions())
	stdLog := logger.StdLogger()

	weakSecrets := weakRuntimeSecretNames(cfg)
	if len(weakSecrets) > 0 {
		stdLog.Fatalf("以下运行时密钥过弱、重复或仍为默认值，请配置彼此独立的强随机密钥: %s", strings.Join(weakSecrets, ", "))
	}
	defaultAdminUser, defaultAdminPass := resolveDefaultAdminCredentials(cfg)
	if unsafeBootstrapAdminPassword(cfg, defaultAdminPass) {
		if cfg.Server.Mode == "release" {
			stdLog.Fatalf("bootstrap.default_admin_password 为已知默认值或不符合密码策略；请配置强密码，或留空以跳过默认管理员初始化")
		}
		stdLog.Printf("警告: bootstrap.default_admin_password 为已知默认值或不符合密码策略")
	}

	// admin_path 的校验必须赶在数据库初始化和 AutoMigrate 之前。
	// 它原本发生在路由注册阶段，也就是迁移跑完之后 —— 那样一个配置字符串不合法
	// 就会留下「schema 已经前进、进程却起不来」的半吊子状态，回滚旧二进制还要面对新库。
	// 提前到这里，配置有问题就干净地退出，什么都没动。
	if web.Enabled() {
		if err := web.ValidateAdminPath(cfg.Web.AdminPath); err != nil {
			stdLog.Fatalf("web.admin_path 配置错误: %v", err)
		}
		fmt.Println(ansiGreen + "Embedded SPAs: admin (" + cfg.Web.AdminPath + "), user (/)" + ansiReset)
	}

	// fullstack 模式下若仍使用默认 admin 路径，提示安全风险
	if web.Enabled() && cfg.Server.Mode == "release" && cfg.Web.AdminPath == "/admin" {
		stdLog.Printf("警告: web.admin_path 仍为默认 /admin，建议修改为不易猜测的路径以降低自动化扫描风险")
	}

	// API、worker、合并模式使用同一只读闸门；检查失败不初始化可写连接、不写升级标记。
	report, err := preview.Check(context.Background(), cfg.Database.Driver, cfg.Database.DSN, preview.Options{
		ConfirmFile: opts.confirmFile, AllowInstall: allowFirstInstall(),
	})
	if err != nil || !report.Ready {
		stdLog.Fatalf("数据库迁移前置检查未通过：%s", strings.Join(report.Blockers, ", "))
	}

	// 自动创建数据目录（fullstack 二进制小白部署免去手动 mkdir）
	for _, dir := range []string{"db", "uploads", "logs"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			stdLog.Printf("警告: 创建目录 %s 失败: %v", dir, err)
		}
	}

	// 初始化数据库
	if err := gormdb.InitDB(cfg.Database.Driver, cfg.Database.DSN, gormdb.DBPoolConfig{
		MaxOpenConns:           cfg.Database.Pool.MaxOpenConns,
		MaxIdleConns:           cfg.Database.Pool.MaxIdleConns,
		ConnMaxLifetimeSeconds: cfg.Database.Pool.ConnMaxLifetimeSeconds,
		ConnMaxIdleTimeSeconds: cfg.Database.Pool.ConnMaxIdleTimeSeconds,
	}, cfg.Server.Mode); err != nil {
		stdLog.Fatalf("数据库初始化失败: %v", err)
	}

	// 先在迁移锁内复核启动预演，再持久化 migration_started，最后才允许建账本或迁移。
	// 标记失败须先退出迁移锁，不能在回调中 os.Exit 跳过回滚和释放锁。
	migrationStarted := time.Now()
	stdLog.Printf("数据库迁移检查开始；首次建立版本记录可能较慢，完成前 HTTP 服务尚未监听")
	err = databasemigrations.MigrateForStartup(report, func() error {
		if err := startupGuard.MarkMigrationStarted(); err != nil {
			printUpdateStateRecoveryHint()
			return fmt.Errorf("记录数据库迁移开始状态失败: %w", err)
		}
		return nil
	})
	if err != nil {
		stdLog.Fatalf("数据库迁移失败（耗时 %s）: %v", time.Since(migrationStarted).Round(time.Millisecond), err)
	}
	stdLog.Printf("数据库迁移检查完成（耗时 %s），继续初始化服务", time.Since(migrationStarted).Round(time.Millisecond))

	// 初始化默认管理员账号
	if defaultAdminPass == "" {
		stdLog.Printf("警告: 未设置 DJ_DEFAULT_ADMIN_PASSWORD 且 bootstrap.default_admin_password 为空，已跳过默认管理员初始化")
	} else if err := adminapplication.InitDefaultAdmin(adminstore.New(gormdb.DB), defaultAdminUser, defaultAdminPass); err != nil {
		stdLog.Printf("警告: 初始化默认管理员失败: %v", err)
	}

	// Route registration is diagnostic detail, not a startup log per endpoint.
	gin.DebugPrintRouteFunc = func(method, path, handler string, handlers int) {
		logger.Debugw("http_route", "method", method, "path", path, "handler", handler, "handlers", handlers)
	}
	// 设置 Gin 模式
	if cfg.Server.Mode == "release" {
		gin.SetMode(gin.ReleaseMode)
	}

	// 走到这里说明迁移与启动初始化均已完成，补充“完整启动”诊断状态。
	// migration_started 已在迁移前可靠落盘，因此这里即使写失败也不会错误放行回滚。
	if err := startupGuard.MarkStartupCompleted(); err != nil {
		stdLog.Printf("警告: 记录升级启动完成状态失败（回滚仍保持不安全状态）: %v", err)
	}
	startupGuard.Release()

	if err := app.Run(app.Options{
		Config:  cfg,
		Logger:  logger.S(),
		Signals: []os.Signal{syscall.SIGINT, syscall.SIGTERM},
		Mode:    opts.mode,
	}); err != nil {
		if selfupdate.RestartRequested() {
			stdLog.Fatalf("重启收尾失败，未执行 exec；服务可能已停止，请手动重启，不自动回滚: %v", err)
		}
		stdLog.Fatalf("服务运行失败: %v", err)
	}

	// Runner has drained HTTP/workers and closed the queue producer. Close the
	// remaining shared clients before exec; deferred cleanup does not run across
	// syscall.Exec. On shutdown failure above, do not claim the old service lives.
	if selfupdate.RestartRequested() {
		if client := cache.Client(); client != nil {
			if err := client.Close(); err != nil {
				stdLog.Fatalf("重启收尾失败，服务已停止，请手动重启: %v", err)
			}
		}
		if gormdb.DB != nil {
			db, err := gormdb.DB.DB()
			if err != nil {
				stdLog.Fatalf("获取数据库关闭句柄失败，请手动重启: %v", err)
			}
			if err := db.Close(); err != nil {
				stdLog.Fatalf("数据库关闭失败，请手动重启: %v", err)
			}
		}
		startupGuard.Release()
		stdLog.Printf("自更新重启：收尾完成；exec 或后续启动失败需手动恢复，不自动回滚数据库")
		if err := selfupdate.FinishRestart(); err != nil {
			stdLog.Fatalf("自更新重启失败: %v", err)
		}
		// exec succeeds without returning; only systemd reaches this exit.
		os.Exit(selfupdate.RestartExitCode)
	}
}

// printUpdateStateRecoveryHint 在「检测到升级现场、但状态写不下去」时给出可执行的出路。
//
// 这条路径是刻意 fail-closed 的：安装目录里还留着一键升级的备份，程序却无法把
// migration_started 落盘。继续启动会让 AutoMigrate 在无人记录的情况下改动 schema，
// 之后一次普通回滚就会被错误放行。停在这里是对的 —— 但光报一句 permission denied，
// 运维根本不知道该动哪个文件，服务就会一直起不来。
func printUpdateStateRecoveryHint() {
	backup, metadata := "<安装目录>/xmall.backup", "<安装目录>/xmall.backup.json"
	if execPath, err := selfupdate.ExecutablePath(); err == nil {
		backup = execPath + ".backup"
		metadata = execPath + ".backup.json"
	}
	fmt.Fprintf(os.Stderr, `
安装目录里存在一键升级留下的状态文件，但程序无法在该目录写入升级状态。
继续启动会让数据库迁移无人记录，之后的回滚可能被错误放行，因此在动数据库之前停下。

请任选其一：
  1) 把安装目录改成服务账号可写（推荐，保留回滚能力）：
       sudo chown -R <服务账号> %s
  2) 确认不再需要这个回滚点，删掉状态文件后重启：
       sudo rm -f %s %s
`, filepath.Dir(backup), backup, metadata)
}

func isWeakSecret(secret string) bool {
	if len(secret) < 32 {
		return true
	}
	normalized := strings.ToLower(secret)
	if strings.Contains(normalized, "change-me") ||
		strings.Contains(normalized, "change-in-production") ||
		strings.Contains(normalized, "your-secret-key") {
		return true
	}
	return false
}

func weakRuntimeSecretNames(cfg *config.Config) []string {
	if cfg == nil {
		return nil
	}
	candidates := []struct {
		name   string
		secret string
	}{
		{name: "app.secret_key", secret: cfg.App.SecretKey},
		{name: "jwt.secret", secret: cfg.JWT.SecretKey},
		{name: "user_jwt.secret", secret: cfg.UserJWT.SecretKey},
	}

	weak := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		if isWeakSecret(candidate.secret) {
			weak = append(weak, candidate.name)
		}
	}
	for idx := range candidates {
		secret := strings.TrimSpace(candidates[idx].secret)
		if secret == "" {
			continue
		}
		for other := 0; other < idx; other++ {
			if secret != strings.TrimSpace(candidates[other].secret) {
				continue
			}
			if !containsString(weak, candidates[other].name) {
				weak = append(weak, candidates[other].name)
			}
			if !containsString(weak, candidates[idx].name) {
				weak = append(weak, candidates[idx].name)
			}
		}
	}
	return weak
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func unsafeBootstrapAdminPassword(cfg *config.Config, password string) bool {
	password = strings.TrimSpace(password)
	if password == "" {
		return false
	}
	switch strings.ToLower(password) {
	case "admin", "admin123", "password", "password123", "change-me", "changeme":
		return true
	}
	return cfg == nil || passwordpolicy.Validate(cfg.Security.PasswordPolicy.ValidationPolicy(), password) != nil
}

// runRollbackCommand 处理 ./xmall rollback [--force]，把二进制换回升级前的备份。
//
// 这是「新版本起不来」时唯一还能用的恢复路径：后台的回滚接口挂在 HTTP 服务上，
// 而 HTTP 服务恰恰就是起不来的那部分。所以这里刻意不加载 config、不连数据库，
// 全程只做本地文件操作——配置写错、数据库连不上都不影响恢复。
func runRollbackCommand(args []string) {
	fs := flag.NewFlagSet("rollback", flag.ExitOnError)
	force := fs.Bool("force", false, "数据库迁移已开始或元数据不可信时仍强制回滚（存在不兼容风险）")
	if err := fs.Parse(args); err != nil {
		os.Exit(1)
	}

	execPath, err := selfupdate.ExecutablePath()
	if err != nil {
		fmt.Fprintf(os.Stderr, "定位可执行文件失败: %v\n", err)
		os.Exit(1)
	}

	info, known, _ := selfupdate.ReadBackupInfo(execPath)
	fmt.Printf("可执行文件: %s\n", execPath)
	switch {
	case !known:
		fmt.Println("备份元数据缺失或损坏，无法判断备份版本，也无法确认数据库结构是否已升级。")
		fmt.Println("这通常出现在从旧版本升级上来的第一次——那次替换由旧程序执行，不会留下元数据。")
	case info.PreviousVersion == "":
		fmt.Printf("当前版本:   %s\n", info.TargetVersion)
		fmt.Println("回滚到:     未知版本（元数据由本版本回填，不含来源版本）")
	default:
		fmt.Printf("当前版本:   %s\n", info.TargetVersion)
		fmt.Printf("回滚到:     %s（%s 完成替换）\n", info.PreviousVersion, constants.DisplayTime(info.SwappedAt, time.RFC3339))
	}
	if known && info.NewVersionStarted {
		fmt.Println("注意:       新版本已成功启动过，数据库结构可能已升级，回滚存在不兼容风险")
	} else if known && info.MigrationStarted {
		fmt.Println("注意:       新版本已开始数据库迁移，即使启动失败也可能留下部分新结构")
	}

	switch err := selfupdate.NewUpdater().Rollback(*force); {
	case err == nil:
		fmt.Println("回滚完成。请重启服务使其生效：systemctl restart <你的 unit 名>")
	case errors.Is(err, selfupdate.ErrNoBackup):
		fmt.Fprintf(os.Stderr, "没有可回滚的备份：%s 不存在\n", execPath+".backup")
		os.Exit(1)
	case errors.Is(err, selfupdate.ErrRollbackUnsafe):
		if known {
			fmt.Fprintln(os.Stderr, "已拒绝回滚：新版本已开始迁移或成功启动，数据库结构可能已升级。")
		} else {
			fmt.Fprintln(os.Stderr, "已拒绝回滚：元数据不可信，无法确认数据库结构是否已升级。")
		}
		fmt.Fprintln(os.Stderr, "确认要承担不兼容风险时，请先备份数据库，再执行：xmall rollback --force")
		os.Exit(1)
	default:
		fmt.Fprintf(os.Stderr, "回滚失败: %v\n", err)
		os.Exit(1)
	}
}

// runAdminSubcommand 处理 ./xmall admin <subcommand>，仅初始化 DB
// 后委托给 internal/admincmd 包，不启动 HTTP / worker / web 等服务。
func runAdminSubcommand(args []string) {
	cfg := config.Load()
	if err := gormdb.InitDB(cfg.Database.Driver, cfg.Database.DSN, gormdb.DBPoolConfig{
		MaxOpenConns:           cfg.Database.Pool.MaxOpenConns,
		MaxIdleConns:           cfg.Database.Pool.MaxIdleConns,
		ConnMaxLifetimeSeconds: cfg.Database.Pool.ConnMaxLifetimeSeconds,
		ConnMaxIdleTimeSeconds: cfg.Database.Pool.ConnMaxIdleTimeSeconds,
	}, cfg.Server.Mode); err != nil {
		fmt.Fprintf(os.Stderr, "init db: %v\n", err)
		os.Exit(1)
	}
	// 重置密码 / 2FA 后需清理鉴权缓存，Redis 不可用不阻断命令
	_ = cache.InitRedis(&cfg.Redis)
	admincmd.Run(args)
}

// resolveDefaultAdminCredentials 解析默认管理员初始化凭据（环境变量优先，其次 config.yml）
func resolveDefaultAdminCredentials(cfg *config.Config) (string, string) {
	user := strings.TrimSpace(os.Getenv("DJ_DEFAULT_ADMIN_USERNAME"))
	pass := strings.TrimSpace(os.Getenv("DJ_DEFAULT_ADMIN_PASSWORD"))
	if cfg == nil {
		return user, pass
	}
	if user == "" {
		user = strings.TrimSpace(cfg.Bootstrap.DefaultAdminUsername)
	}
	if pass == "" {
		pass = strings.TrimSpace(cfg.Bootstrap.DefaultAdminPassword)
	}
	return user, pass
}
