package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"goim/internal/ai"
	"goim/internal/buildinfo"
	"goim/internal/bundle"
	"goim/internal/core"
	"goim/internal/desktop"
	"goim/internal/domain"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	data := flag.String("data-dir", "", "独立数据目录（默认系统用户配置目录下 GoIM）")
	listen := flag.String("listen", "0.0.0.0:47842", "TCP 监听地址；独立实例可使用 127.0.0.1:0")
	name := flag.String("name", "", "首次或本次使用的昵称")
	peers := flag.String("connect", "", "启动后连接的 IP:端口，以逗号分隔")
	noDiscovery := flag.Bool("no-discovery", false, "关闭 UDP 自动发现（保留真实 TCP 通信）")
	noIPMSG := flag.Bool("no-ipmsg", false, "关闭旧版 IPMSG 兼容服务")
	noCompatibility := flag.Bool("no-compatibility", false, "本次运行不自动启动内网通和飞鸽／飞秋兼容服务")
	showVersion := flag.Bool("version", false, "显示版本")
	downloadDir := flag.String("download-dir", "", "显式覆盖文件保存目录，适用于独立测试实例")
	softwareRendering := flag.Bool("software-rendering", false, "本次使用软件渲染（兼容模式），用于规避显卡驱动卡死或花屏")
	flag.Parse()
	build := buildinfo.Current()
	revision := build.Revision
	if revision == "" {
		revision = "working-tree"
	}
	version := fmt.Sprintf("%s (%s)", build.Version, revision)
	if *showVersion {
		fmt.Println("GoIM " + version)
		return nil
	}
	if err := bundle.Configure(); err != nil {
		return err
	}
	restart, err := restartArguments(flag.CommandLine)
	if err != nil {
		return err
	}
	directory, err := core.ResolveDataDirectory(*data)
	if err != nil {
		return err
	}
	n, err := openOrActivate(core.Options{
		DataDir: directory, Listen: *listen, Name: *name,
		DisableDiscovery: *noDiscovery, DisableIPMSG: *noIPMSG,
		DisableCompatibility: *noCompatibility,
		Version:              version, DownloadDir: *downloadDir,
	})
	if err != nil {
		return err
	}
	if n == nil {
		return nil // the running instance accepted the reopen request
	}
	defer n.Close()
	var reopen <-chan struct{}
	if activation, err := listenForActivation(n.DataDir()); err != nil {
		log.Printf("无法启用快捷方式唤回窗口：%v", err)
	} else {
		defer activation.close()
		reopen = activation.requests
	}

	for _, address := range strings.Split(*peers, ",") {
		if strings.TrimSpace(address) != "" {
			n.Connect(address)
		}
	}
	applySoftwareRendering(*softwareRendering, n.Snapshot().Settings.DisableHardwareAcceleration)
	var aiService domain.AIService
	assistant, aiErr := ai.New(ai.Options{DataDir: n.DataDir(), Backend: n, Secrets: newAISecrets(n.DataDir())})
	if aiErr != nil {
		log.Printf("AI 服务未启动：%v", aiErr)
	} else {
		aiService = assistant
		defer assistant.Close()
	}
	return desktop.Run(n, restart, reopen, aiService)
}

func applySoftwareRendering(flagEnabled, disabledInSettings bool) {
	if flagEnabled {
		_ = os.Setenv("VIVA_SOFTWARE_RENDERING", "1")
		return
	}
	if _, envSet := os.LookupEnv("VIVA_SOFTWARE_RENDERING"); envSet {
		return
	}
	if disabledInSettings {
		_ = os.Setenv("VIVA_SOFTWARE_RENDERING", "1")
	}
}

// A replacement process can start in a different working directory. Preserve
// the meaning of GoIM's two directory flags when the installer relaunches it.
func restartArguments(flags *flag.FlagSet) ([]string, error) {
	args := make([]string, 0, flags.NFlag())
	var pathErr error
	flags.Visit(func(f *flag.Flag) {
		value := f.Value.String()
		if value != "" && (f.Name == "data-dir" || f.Name == "download-dir") {
			path, err := filepath.Abs(value)
			if err != nil {
				pathErr = fmt.Errorf("resolve --%s: %w", f.Name, err)
				return
			}
			value = path
		}
		args = append(args, "--"+f.Name+"="+value)
	})
	return args, pathErr
}
