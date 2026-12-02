package main

import (
	"context"
	"fmt"
	"time"

	"github.com/Everything-is-one/panelvps/internal/softstore"
)

// runAppCmd 让安装脚本能复用商店的清单去预装软件。
//
// 存在的理由：Xray 不是系统包，装它要下载官方 zip、挑出 xray 与 geo 数据、
// 放到 /usr/local/bin 与 /usr/local/share/xray，还要停用随包安装的
// xray.service（面板自己 spawn 进程，两个实例会抢同一个端口）。这套步骤
// 商店清单里已经写全了，安装脚本没必要再用 bash 抄一遍——抄一遍就有两份
// 会漂移的真相，改了一处忘另一处。
//
// 用法：
//
//	panelvps app list             列出清单与是否已装
//	panelvps app install <slug>   执行安装计划的全部步骤
func runAppCmd(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: panelvps app list | panelvps app install <slug>")
	}

	st, err := softstore.Load()
	if err != nil {
		return err
	}

	switch args[0] {
	case "list":
		for _, m := range st.List() {
			state := "未安装"
			// 已装的软件不该出现在「可装」列表里，这里顺带把版本带出来
			if v, ok := softstore.Installed(m); ok {
				state = "已安装 " + v
			}
			fmt.Printf("%-10s %-8s %s\n", m.Slug, state, m.Name)
		}
		return nil

	case "install":
		if len(args) < 2 {
			return fmt.Errorf("用法: panelvps app install <slug>")
		}
		slug := args[1]
		m, err := st.Get(slug)
		if err != nil {
			return err
		}
		// 已装就当作成功：安装脚本每次升级都会跑一遍，重复装既浪费时间，
		// 也会把正在用的 xray 二进制换成刚下载的新版本——那属于「升级」，
		// 该由人在商店里决定，不该被一次面板升级顺带做掉。
		if v, ok := softstore.Installed(m); ok {
			fmt.Printf("%s 已安装（%s），跳过\n", m.Name, v)
			return nil
		}

		fmt.Printf("安装 %s（%s）\n", m.Name, m.Version)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		// 无人值守场景没有「确认强制安装」这一步，内存门槛必须放行：
		// 低配机器上一台 512MB 的 VPS 也应该装得上 40MB 的 Xray。
		if err := st.Install(ctx, slug, func(s string) { fmt.Println("  " + s) }, true); err != nil {
			return err
		}
		return nil
	}

	return fmt.Errorf("未知的 app 子命令: %s（可用: list / install）", args[0])
}
