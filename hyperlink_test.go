package main

import (
	"net/url"
	"testing"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/test"
)

func TestURLHyperlinkHover(t *testing.T) {
	app := test.NewTempApp(t)
	window := app.NewWindow("Link tooltip")
	defer window.Close()
	window.SetPadded(false)
	link := newURLHyperlink("Release information", nil)
	window.SetContent(link.withTooltip(container.NewVBox(link)))
	window.Resize(fyne.NewSize(360, 200))
	window.Show()

	pointer := fyne.NewPos(10, 10)
	test.MoveMouse(window.Canvas(), pointer)
	if link.tooltip.Visible() {
		t.Fatal("link without a destination showed a tooltip")
	}

	destination := &url.URL{Scheme: "https", Host: "example.com", Path: "/releases", RawQuery: "tag=v1"}
	link.SetURL(destination)
	test.MoveMouse(window.Canvas(), pointer)
	if !link.tooltip.Visible() || link.address.Text != destination.String() {
		t.Fatalf("expected a visible tooltip with %q, got %q", destination, link.address.Text)
	}

	clicked := false
	link.OnTapped = func() { clicked = true }
	test.TapCanvas(window.Canvas(), pointer)
	if !clicked {
		t.Fatal("visible tooltip prevented link activation")
	}

	test.MoveMouse(window.Canvas(), fyne.NewPos(320, 10))
	if link.tooltip.Visible() {
		t.Fatal("tooltip remained visible outside the link text")
	}
	test.MoveMouse(window.Canvas(), pointer)
	link.Hide()
	if link.tooltip.Visible() {
		t.Fatal("tooltip remained visible after hiding the link")
	}
}
