package desktop

import (
	"strings"

	"github.com/vivaui/viva/ui"
	"goim/internal/domain"
	"goim/internal/i18n"
)

func (p *Panels) drawAIMCPImportDialog(theme ui.Theme) {
	a := &p.ai
	dialog := p.aiDialog("粘贴 MCP 配置", "支持 HTTP 配置对象及单个 mcpServers 条目。应用后可检查地址、Headers 和工具权限，再保存。", "import-json")
	var cancel, apply bool
	dialog.Body(func() {
		ui.Column().FillWidth().Gap(12).Children(func() {
			editor := ui.TextArea(&a.importJSON, i18n.T("MCP JSON 配置"), `{"type":"http","url":"http://127.0.0.1:8000/mcp","headers":{}}`, ui.WithID(p.aiID("import-json")))
			if !a.showImport {
				editor = editor.Secure()
			}
			editor.FillWidth().Height(min(float32(260), p.aiDialogBodyHeight()-80))
			if ui.Checkbox(&a.showImport, i18n.T("显示配置内容，可能包含凭据")).Changed() {
				ui.After(func() { a.importJSON.Secure = !a.showImport })
			}
			p.aiDialogError(theme)
		})
	})
	dialog.Footer(func() {
		cancel = dialogActionButton(p.aiID("cancel"), i18n.T("取消")).Outline().Clicked()
		apply = dialogActionButton(p.aiID("apply-import"), i18n.T("应用到表单")).Clicked()
	})
	if cancel || dialog.Dismissed() {
		a.closeModal()
	} else if apply {
		ui.After(p.applyAIMCPImport)
	}
}

func (p *Panels) applyAIMCPImport() {
	a := &p.ai
	server, values, err := domain.ParseMCPImport(a.importJSON.Text())
	if err != nil {
		a.error = i18n.T(err.Error())
		return
	}
	// Keep the editor bound to the same name when the pasted configuration has no name.
	p.openAIServer(server)
	a.editingID = ""
	for i := range a.headerChoices {
		for _, value := range values {
			if strings.EqualFold(a.headerChoices[i].name.Text(), value.Name) {
				a.headerChoices[i].value.SetText(value.Value)
			}
		}
	}
}
