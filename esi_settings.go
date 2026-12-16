package main

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"
)

const (
	esiAuthMode  = "ESI Auth"
	esiProxyMode = "ESI Proxy"
)

func (ui *analyzerUI) initESISettings() {
	ui.esiMode = widget.NewRadioGroup([]string{esiAuthMode, esiProxyMode}, nil)
	ui.esiMode.Horizontal = true
	ui.esiMode.Required = true
	ui.esiMode.SetSelected(esiAuthMode)
	ui.proxyURL = widget.NewEntry()
	ui.proxyURL.SetPlaceHolder(defaultESIProxyURL)
	ui.proxyURL.Validator = func(value string) error { _, err := parseESIProxyURL(value); return err }
	ui.proxyStatus = widget.NewLabel("")
	ui.proxyStatus.Wrapping = fyne.TextWrapWord
	ui.saveESI = widget.NewButton("Save application configuration", func() { ui.requestESIConfiguration("configure") })
	ui.cancelProxy = widget.NewButton("Cancel registration", func() {
		if ui.cancelProxyRequest != nil {
			ui.cancelProxyRequest()
		}
	})
	ui.cancelProxy.Hide()
	ui.callback = widget.NewEntry()
	ui.callback.SetPlaceHolder(esiCallbackURL(defaultESICallbackPort) + " (default)")
	ui.callback.Validator = func(value string) error { _, err := parseESICallback(value); return err }
	changed := func(string) {
		if !ui.settingESI {
			ui.esiSettingsDirty = true
		}
	}
	ui.clientID.OnChanged = changed
	ui.callback.OnChanged = changed
	ui.proxyURL.OnChanged = changed
}

func parseESICallback(value string) (int, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return defaultESICallbackPort, nil
	}
	parsed, err := url.Parse(value)
	if err == nil {
		port, portErr := parseCallbackPort(parsed.Port())
		if portErr == nil && value == esiCallbackURL(port) {
			return port, nil
		}
	}
	return 0, fmt.Errorf("callback must be http://localhost:<port>/callback, with a port from 1 to 65535")
}

func (ui *analyzerUI) loadESIConfiguration(clientID string, port int) {
	ui.settingESI = true
	defer func() { ui.settingESI = false }()
	if clientID == defaultESIClientID {
		clientID = ""
	}
	ui.clientID.SetText(clientID)
	callback := ""
	if port != defaultESICallbackPort {
		callback = esiCallbackURL(port)
	}
	ui.callback.SetText(callback)
}

func (ui *analyzerUI) setESIStatus(message string) {
	ui.esiStatus.SetText(message)
}

func (ui *analyzerUI) requestESIConfiguration(kind string) {
	if ui.cancelProxyRequest != nil {
		return
	}
	if kind == "configure" && ui.esiMode.Selected == esiProxyMode {
		if ui.cancelESILogin != nil {
			ui.proxyStatus.SetText("Finish or cancel EVE sign-in first.")
			return
		}
		base, err := parseESIProxyURL(ui.proxyURL.Text)
		if err != nil {
			ui.proxyStatus.SetText(err.Error())
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		if !ui.requestESI(esiAction{Kind: "proxy", ProxyURL: base, ProxyContext: ctx}) {
			cancel()
			ui.proxyStatus.SetText("ESI is busy. Try again shortly.")
			return
		}
		if ui.esiLoginDialog != nil {
			ui.esiLoginDialog.Close()
		}
		ui.cancelProxyRequest = cancel
		ui.proxyStatus.SetText("Connecting to ESI Proxy…")
		ui.esiMode.Disable()
		ui.proxyURL.Disable()
		ui.saveESI.Disable()
		ui.connect.Disable()
		ui.cancelProxy.Show()
		if ui.cancelESIRefresh != nil {
			ui.cancelESIRefresh()
		}
		return
	}
	if kind == "connect" && ui.proxyActive {
		return
	}
	port, err := parseESICallback(ui.callback.Text)
	if err != nil {
		ui.setESIStatus(err.Error())
		return
	}
	clientID := strings.TrimSpace(ui.clientID.Text)
	if clientID == "" {
		clientID = defaultESIClientID
	}
	action := esiAction{Kind: kind, ClientID: clientID, CallbackPort: port}
	if kind == "connect" {
		for _, check := range ui.loginScopeChecks {
			if check.Checked {
				action.Scopes = append(action.Scopes, check.Text)
			}
		}
		ui.requestESILogin(action)
		return
	}
	if ui.requestESI(action) {
		ui.setESIStatus("ESI request queued…")
		if ui.cancelESIRefresh != nil {
			ui.cancelESIRefresh()
		}
	}
}

func (ui *analyzerUI) showProxyCode(code string) {
	ui.proxyStatus.SetText("In ESI Proxy, open Applications and double-click Evela. Approve only if the code matches " + code + ".")
	ui.esiApplication.Refresh()
}

func (ui *analyzerUI) finishProxyRequest(message string) {
	ui.cancelProxyRequest()
	ui.cancelProxyRequest = nil
	ui.proxyStatus.SetText(message)
	ui.esiMode.Enable()
	ui.proxyURL.Enable()
	ui.saveESI.Enable()
	ui.connect.Enable()
	ui.cancelProxy.Hide()
}

func (ui *analyzerUI) setProxyActive(active bool) {
	ui.proxyActive = active
	if active {
		ui.connect.SetText("Refresh ESI Proxy")
		ui.connect.OnTapped = func() { ui.requestESI(esiAction{Kind: "refresh"}) }
	} else {
		ui.connect.SetText("Sign in with EVE Online")
		ui.connect.OnTapped = ui.openESILogin
	}
}

func (ui *analyzerUI) openESISettings() {
	if ui.esiDialog != nil {
		ui.esiDialog.Show()
		return
	}
	portal, _ := url.Parse("https://developers.eveonline.com/applications")
	developerLink := newURLHyperlink("Open EVE developer applications", portal)
	applicationForm := widget.NewForm(widget.NewFormItem("Client ID", ui.clientID), widget.NewFormItem("Callback", ui.callback))
	direct := container.NewVBox(applicationForm, developerLink)
	proxy := container.NewVBox(widget.NewForm(widget.NewFormItem("ESI Proxy", ui.proxyURL)), ui.proxyStatus)
	content := container.NewVBox(ui.esiMode, direct, proxy,
		widget.NewLabel("Scopes:\n"+strings.Join(esiScopes, "\n")),
		container.NewHBox(ui.saveESI, ui.cancelProxy))
	showMode := func(mode string) {
		if mode == esiProxyMode {
			direct.Hide()
			proxy.Show()
			ui.saveESI.SetText("Connect to ESI Proxy")
		} else {
			proxy.Hide()
			direct.Show()
			ui.saveESI.SetText("Save application configuration")
		}
		content.Refresh()
	}
	ui.esiMode.OnChanged = func(mode string) {
		if !ui.settingESI {
			ui.esiSettingsDirty = true
		}
		showMode(mode)
	}
	showMode(ui.esiMode.Selected)
	application := container.NewVScroll(content)
	ui.esiApplication = application
	ui.esiDialog = newPopupWindow("ESI configuration", developerLink.withTooltip(application), ui.window)
	ui.esiDialog.SetOnClosed(func() {
		if ui.cancelProxyRequest != nil {
			ui.cancelProxyRequest()
		}
		ui.esiDialog = nil
	})
	ui.esiDialog.Resize(fyne.NewSize(780, 420))
	ui.esiDialog.Show()
}
