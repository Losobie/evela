package main

import (
	"net/url"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
)

type urlHyperlink struct {
	*widget.Hyperlink

	layer      *fyne.Container
	tooltip    *fyne.Container
	address    *widget.Label
	background *canvas.Rectangle
}

func newURLHyperlink(text string, destination *url.URL) *urlHyperlink {
	link := &urlHyperlink{Hyperlink: widget.NewHyperlink(text, destination)}
	link.ExtendBaseWidget(link)
	return link
}

// withTooltip puts the tooltip above the window content, including scroll areas,
// while leaving pointer events with the widgets underneath.
func (link *urlHyperlink) withTooltip(content fyne.CanvasObject) fyne.CanvasObject {
	link.address = widget.NewLabel("")
	link.address.Wrapping = fyne.TextWrapBreak
	link.background = canvas.NewRectangle(theme.Color(theme.ColorNameOverlayBackground))
	link.tooltip = container.NewStack(link.background, link.address)
	link.tooltip.Hide()
	link.layer = container.NewWithoutLayout(link.tooltip)
	return container.NewStack(content, link.layer)
}

func (link *urlHyperlink) MouseIn(event *desktop.MouseEvent) {
	link.MouseMoved(event)
}

func (link *urlHyperlink) MouseMoved(event *desktop.MouseEvent) {
	link.Hyperlink.MouseMoved(event)
	if link.Cursor() != desktop.PointerCursor || link.URL == nil {
		link.hideTooltip()
		return
	}
	if link.tooltip != nil && !link.tooltip.Visible() {
		link.showTooltip()
	}
}

func (link *urlHyperlink) MouseOut() {
	link.Hyperlink.MouseOut()
	link.hideTooltip()
}

func (link *urlHyperlink) Hide() {
	link.MouseOut()
	link.Hyperlink.Hide()
}

func (link *urlHyperlink) SetURL(destination *url.URL) {
	link.Hyperlink.SetURL(destination)
	if destination == nil {
		link.hideTooltip()
	} else if link.tooltip != nil && link.tooltip.Visible() {
		link.showTooltip()
	}
}

func (link *urlHyperlink) hideTooltip() {
	if link.tooltip != nil && link.tooltip.Visible() {
		link.tooltip.Hide()
	}
}

func (link *urlHyperlink) showTooltip() {
	if link.layer == nil || link.layer.Size().IsZero() {
		return
	}
	address := link.URL.String()
	th := link.Theme()
	driver := fyne.CurrentApp().Driver()
	bounds := link.layer.Size()
	padding := th.Size(theme.SizeNamePadding)
	width := fyne.MeasureText(address, th.Size(theme.SizeNameText), link.address.TextStyle).Width
	width = fyne.Min(width+2*th.Size(theme.SizeNameInnerPadding)+padding, bounds.Width)

	link.address.Resize(fyne.NewSize(width, link.address.Size().Height))
	link.address.SetText(address)
	size := fyne.NewSize(width, link.address.MinSize().Height)
	pos := driver.AbsolutePositionForObject(link).Subtract(driver.AbsolutePositionForObject(link.layer))
	x := fyne.Max(0, fyne.Min(pos.X, bounds.Width-size.Width))
	y := pos.Y + link.Size().Height + padding
	if y+size.Height > bounds.Height {
		y = fyne.Max(0, pos.Y-size.Height-padding)
	}

	link.background.FillColor = th.Color(theme.ColorNameOverlayBackground, fyne.CurrentApp().Settings().ThemeVariant())
	link.background.StrokeColor = th.Color(theme.ColorNameSeparator, fyne.CurrentApp().Settings().ThemeVariant())
	link.background.StrokeWidth = 1
	link.background.CornerRadius = th.Size(theme.SizeNamePopupRadius)
	link.tooltip.Move(fyne.NewPos(x, y))
	link.tooltip.Resize(size)
	link.tooltip.Show()
	link.background.Refresh()
}
