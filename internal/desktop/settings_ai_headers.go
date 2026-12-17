package desktop

import (
	"strings"

	"github.com/vivaui/viva/ui"
	"goim/internal/domain"
	"goim/internal/i18n"
)

func (a *aiSettingsPanel) addHeaderChoice(header domain.AIMCPHeader) {
	h := aiHeaderChoice{id: aiNewID("header-"), fromEnv: header.ValueEnv != ""}
	h.name.SetText(header.Name)
	h.env.SetText(header.ValueEnv)
	h.prefix.SetText(header.Prefix)
	h.value.Secure = true
	a.headerChoices = append(a.headerChoices, h)
}

func (a *aiSettingsPanel) headerValues() []domain.AIMCPHeaderValue {
	var values []domain.AIMCPHeaderValue
	for _, h := range a.headerChoices {
		if !h.fromEnv && h.value.Text() != "" {
			values = append(values, domain.AIMCPHeaderValue{Name: strings.TrimSpace(h.name.Text()), Value: h.value.Text()})
		}
	}
	return values
}

func (p *Panels) drawAIHTTPHeaders(theme ui.Theme) {
	a := &p.ai
	ui.Column().FillWidth().Gap(8).Children(func() {
		ui.Row().FillWidth().Items(ui.Center).Gap(12).Children(func() {
			ui.Text("HTTP Headers").Grow(1)
			if namedButton(p.aiID("add-header"), i18n.T("添加 Header")).Small().Outline().Disabled(len(a.headerChoices) >= 16).Clicked() {
				ui.After(func() { a.addHeaderChoice(domain.AIMCPHeader{Name: "Authorization"}) })
			}
		})
		ui.Paragraph(i18n.T("按服务要求设置 Authorization、X-API-Key 等请求头。直接填写完整值，或引用环境变量。留空保留已保存值。"), 4).Muted()
		for i := range a.headerChoices {
			header := &a.headerChoices[i]
			ui.Key(header.id)
			ui.Column().FillWidth().Gap(7).Pad(10).Radius(radiusCard).Border(1, theme.Border).Children(func() {
				ui.Row().FillWidth().Gap(10).Children(func() {
					ui.TextField(&header.name, i18n.T("Header 名称"), "Authorization", ui.WithID(p.aiID(header.id+"-name"))).Grow(1).Basis(0)
					if ui.Button(i18n.T("移除")).Small().Outline().Clicked() {
						id := header.id
						ui.After(func() {
							for j := range a.headerChoices {
								if a.headerChoices[j].id == id {
									a.headerChoices[j].value.SetText("")
									a.headerChoices = append(a.headerChoices[:j], a.headerChoices[j+1:]...)
									break
								}
							}
						})
					}
				})
				if ui.Checkbox(&header.fromEnv, i18n.T("从环境变量读取")).Changed() {
					ui.After(func() { header.value.SetText("") })
				}
				if header.fromEnv {
					ui.TextField(&header.env, i18n.T("Header 环境变量"), "GOIM_MCP_AUTH", ui.WithID(p.aiID(header.id+"-env"))).FillWidth()
				} else {
					ui.TextField(&header.value, i18n.T("Header 值"), i18n.T("例如 Bearer 后跟令牌，留空保留已保存值"), ui.WithID(p.aiID(header.id+"-value"))).FillWidth()
				}
				if header.prefix.Text() != "" {
					ui.TextField(&header.prefix, i18n.T("值前缀"), "Bearer ", ui.WithID(p.aiID(header.id+"-prefix"))).FillWidth()
				}
			})
		}
	})
}
