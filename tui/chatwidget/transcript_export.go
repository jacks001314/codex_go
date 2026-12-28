package chatwidget

// Transcript export picker mirrors Rust's /export popup (chatwidget
// transcript_export.rs #70205): copy or save the complete Markdown transcript,
// or while a turn is running, the currently loaded snapshot only.
const (
	TranscriptExportPickerViewID    = "transcript-export"
	TranscriptExportOptionClipboard = "clipboard"
	TranscriptExportOptionFile      = "file"
)

// LoadedTranscriptExportWarning is Rust's LOADED_ONLY_WARNING shown when /export
// captures an active conversation before its paginated history may be complete.
const LoadedTranscriptExportWarning = "Save loaded messages only. Older pages may be missing."

// NewTranscriptExportView builds the /export destination picker for a completed
// conversation.
func NewTranscriptExportView() SelectionView {
	return NewTranscriptExportViewWithLoadedOnly(false)
}

// NewTranscriptExportViewWithLoadedOnly builds the /export destination picker,
// switching the copy and warning to the loaded-only wording during a turn.
func NewTranscriptExportViewWithLoadedOnly(loadedOnly bool) SelectionView {
	subtitle := "Save the complete conversation as Markdown"
	copyDescription := "Copy the complete Markdown transcript"
	if loadedOnly {
		subtitle = LoadedTranscriptExportWarning
		copyDescription = "Copy the loaded Markdown transcript"
	}
	return SelectionView{
		ViewID:      TranscriptExportPickerViewID,
		Title:       "Export conversation",
		Subtitle:    subtitle,
		FooterHint:  "Press enter to confirm or esc to go back",
		AllowCancel: true,
		Items: []SelectionItem{
			{
				ID:              TranscriptExportOptionClipboard,
				Name:            "Copy to clipboard",
				Description:     copyDescription,
				DismissOnSelect: true,
			},
			{
				ID:              TranscriptExportOptionFile,
				Name:            "Save to file",
				Description:     "Choose a Markdown filename",
				DismissOnSelect: true,
			},
		},
	}
}
