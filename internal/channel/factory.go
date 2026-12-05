// SPDX-License-Identifier: AGPL-3.0-or-later

package channel

import "github.com/Xustalis/OpenPanda/internal/config"

// RegisterFromConfig constructs and registers every enabled platform driver
// declared in cfg onto gw.
func RegisterFromConfig(gw *Gateway, cfg config.ChannelsConfig) int {
	if gw == nil || !cfg.Enabled {
		return 0
	}
	count := 0
	if cfg.Weixin.Enabled {
		gw.Register(NewWeixinDriver(cfg.Weixin))
		count++
	}
	if cfg.Feishu.Enabled {
		gw.Register(NewFeishuDriver(cfg.Feishu))
		count++
	}
	if cfg.WeCom.Enabled {
		gw.Register(NewWeComDriver(cfg.WeCom))
		count++
	}
	if cfg.QQ.Enabled {
		gw.Register(NewQQDriver(cfg.QQ))
		count++
	}
	if cfg.DingTalk.Enabled {
		gw.Register(NewDingTalkDriver(cfg.DingTalk))
		count++
	}
	if cfg.Telegram.Enabled {
		gw.Register(NewTelegramDriver(cfg.Telegram))
		count++
	}
	return count
}
