package adapter

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"

	"printsystem/contracts"
)

// preparePDF applies page ranges, odd/even parity and reverse order to the
// document itself (original numbering), so the result does not depend on
// driver-specific page-set/reverse behavior.
func preparePDF(ctx context.Context, inPath string, settings contracts.PrintSettings, pageCount int) (path string, cleanup func(), err error) {
	noop := func() {}
	count := pageCount
	if count <= 0 {
		count, err = api.PageCountFile(ctx, inPath)
		if err != nil {
			return "", noop, fmt.Errorf("не удалось прочитать PDF: %w", err)
		}
	}
	var selected []int
	if settings.Pages.Mode == "ranges" && len(settings.Pages.Ranges) > 0 {
		for _, r := range settings.Pages.Ranges {
			from, to := r.From, r.To
			if from < 1 {
				from = 1
			}
			if to > count {
				to = count
			}
			for p := from; p <= to; p++ {
				selected = append(selected, p)
			}
		}
	} else {
		for p := 1; p <= count; p++ {
			selected = append(selected, p)
		}
	}
	if settings.PageParity == "odd" || settings.PageParity == "even" {
		filtered := selected[:0]
		for _, p := range selected {
			if (settings.PageParity == "odd" && p%2 == 1) || (settings.PageParity == "even" && p%2 == 0) {
				filtered = append(filtered, p)
			}
		}
		selected = filtered
	}
	if settings.ReverseOrder {
		for i, j := 0, len(selected)-1; i < j; i, j = i+1, j-1 {
			selected[i], selected[j] = selected[j], selected[i]
		}
	}
	if len(selected) == 0 {
		return "", noop, errors.New("выбранные параметры страниц не содержат ни одной страницы")
	}
	identity := len(selected) == count
	if identity {
		for i, p := range selected {
			if p != i+1 {
				identity = false
				break
			}
		}
	}
	if identity {
		return inPath, noop, nil
	}
	tmp, err := os.CreateTemp("", "print54-prep-*.pdf")
	if err != nil {
		return "", noop, err
	}
	tmpPath := tmp.Name()
	tmp.Close()
	conf := model.NewDefaultConfiguration()
	sel := make([]string, len(selected))
	for i, p := range selected {
		sel[i] = strconv.Itoa(p)
	}
	if err := api.CollectFile(ctx, inPath, tmpPath, sel, conf); err != nil {
		_ = os.Remove(tmpPath)
		return "", noop, fmt.Errorf("не удалось подготовить страницы PDF: %w", err)
	}
	return tmpPath, func() { _ = os.Remove(tmpPath) }, nil
}

func safeTitle(title string) string {
	title = strings.TrimSpace(title)
	title = strings.ReplaceAll(title, "\n", " ")
	title = strings.ReplaceAll(title, "\r", " ")
	if len([]rune(title)) > 80 {
		title = string([]rune(title)[:80])
	}
	if title == "" {
		title = "Print job"
	}
	return title
}
