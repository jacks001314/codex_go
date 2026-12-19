package historynotes

// historyNotesOutputSchema mirrors the typed Code Mode results in Rust
// responses.rs (#69132). The harness contract advertises these schemas only
// for tools exposed exclusively through Code Mode.
func historyNotesOutputSchema(action Action) map[string]any {
	switch action {
	case HistoryListWindows:
		return pageOutputSchema(map[string]any{
			"type": "array",
			"prefixItems": []any{
				map[string]any{"type": "string"},
				map[string]any{"type": "integer"},
			},
			"minItems": 2,
			"maxItems": 2,
		})
	case HistoryListItems:
		return pageOutputSchema(listedItemOutputSchema())
	case HistoryReadItem:
		return historyReadItemOutputSchema()
	case HistorySearchContents:
		return pageOutputSchema(searchMatchOutputSchema())
	case NotesListFilesByPrefix:
		return pageOutputSchema(fileMetadataOutputSchema())
	case NotesReadFile:
		return notesReadFileOutputSchema()
	case NotesSearchContents:
		return pageOutputSchema(fileMatchesOutputSchema())
	default:
		return writeResultOutputSchema()
	}
}

func nullableOutputType(name string) map[string]any {
	return map[string]any{"type": []any{name, "null"}}
}

// pageOutputSchema mirrors Rust Page<R>: results, n_returned, and the optional
// rows_omitted and next_cursor pagination fields.
func pageOutputSchema(result map[string]any) map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"results":      map[string]any{"type": "array", "items": result},
			"n_returned":   map[string]any{"type": "integer"},
			"rows_omitted": nullableOutputType("integer"),
			"next_cursor":  nullableOutputType("string"),
		},
		"required": []string{"results", "n_returned"},
	}
}

func itemMetadataOutputProperties() map[string]any {
	return map[string]any{
		"timestamp": map[string]any{"type": "string"},
		"role": map[string]any{
			"type": "string",
			"enum": []any{"user", "assistant", "tool", "system", "developer"},
		},
		"tool_namespace": nullableOutputType("string"),
		"tool_name":      nullableOutputType("string"),
	}
}

func itemLocationOutputSchema() map[string]any {
	properties := itemMetadataOutputProperties()
	properties["agent_name"] = map[string]any{"type": "string"}
	properties["window_id"] = map[string]any{"type": "string"}
	properties["item_id"] = map[string]any{"type": "string"}
	return map[string]any{
		"type":       "object",
		"properties": properties,
		"required":   []string{"agent_name", "window_id", "item_id", "timestamp", "role"},
	}
}

func listedItemOutputSchema() map[string]any {
	schema := itemLocationOutputSchema()
	properties := schema["properties"].(map[string]any)
	properties["truncated_content"] = map[string]any{"type": "string"}
	properties["content_incomplete"] = map[string]any{"type": "boolean"}
	schema["required"] = append(schema["required"].([]string), "truncated_content", "content_incomplete")
	return schema
}

func searchMatchOutputSchema() map[string]any {
	schema := itemLocationOutputSchema()
	properties := schema["properties"].(map[string]any)
	properties["matched_snippet"] = map[string]any{"type": "string"}
	properties["content_incomplete"] = map[string]any{"type": "boolean"}
	schema["required"] = append(schema["required"].([]string), "matched_snippet", "content_incomplete")
	return schema
}

func historyReadItemOutputSchema() map[string]any {
	properties := itemMetadataOutputProperties()
	properties["content"] = map[string]any{"type": "string"}
	properties["n_chars"] = map[string]any{"type": "integer"}
	properties["next_offset_chars"] = map[string]any{"type": "integer"}
	properties["attachments"] = map[string]any{"type": "array", "items": historyAttachmentOutputSchema()}
	return map[string]any{
		"type":       "object",
		"properties": properties,
		"required":   []string{"timestamp", "role", "content", "n_chars", "next_offset_chars"},
	}
}

// historyAttachmentOutputSchema mirrors Rust FunctionCallOutputContentItem,
// the media items attached to a history read result.
func historyAttachmentOutputSchema() map[string]any {
	return map[string]any{
		"anyOf": []any{
			historyAttachmentVariantOutputSchema("input_text", []string{"text"}, map[string]any{
				"text": map[string]any{"type": "string"},
			}),
			historyAttachmentVariantOutputSchema("input_image", nil, map[string]any{
				"image_url": map[string]any{"type": "string"},
				"file_id":   map[string]any{"type": "string"},
				"detail": map[string]any{
					"type": "string",
					"enum": []any{"auto", "low", "high", "original"},
				},
			}),
			historyAttachmentVariantOutputSchema("input_audio", nil, map[string]any{
				"audio_url": map[string]any{"type": "string"},
				"file_id":   map[string]any{"type": "string"},
			}),
			historyAttachmentVariantOutputSchema("encrypted_content", []string{"encrypted_content"}, map[string]any{
				"encrypted_content": map[string]any{"type": "string"},
			}),
		},
	}
}

func historyAttachmentVariantOutputSchema(tag string, required []string, properties map[string]any) map[string]any {
	allProperties := map[string]any{"type": map[string]any{"const": tag}}
	for name, value := range properties {
		allProperties[name] = value
	}
	return map[string]any{
		"type":       "object",
		"properties": allProperties,
		"required":   append([]string{"type"}, required...),
	}
}

func fileMetadataOutputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":          map[string]any{"type": "string"},
			"n_lines":       map[string]any{"type": "integer"},
			"size_in_bytes": map[string]any{"type": "integer"},
		},
		"required": []string{"path", "n_lines", "size_in_bytes"},
	}
}

func notesReadFileOutputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"text":              map[string]any{"type": "string"},
			"returned_lines":    map[string]any{"type": "integer"},
			"next_offset_chars": nullableOutputType("integer"),
		},
		"required": []string{"text", "returned_lines"},
	}
}

func fileMatchesOutputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{"type": "string"},
			"matches": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "array",
					"prefixItems": []any{
						map[string]any{"type": "integer"},
						map[string]any{"type": "string"},
					},
					"minItems": 2,
					"maxItems": 2,
				},
			},
			"line_truncated": map[string]any{"type": "boolean"},
			"match_count":    map[string]any{"type": "integer"},
			"next_cursor":    nullableOutputType("string"),
		},
		"required": []string{"path", "matches", "line_truncated", "match_count"},
	}
}

func writeResultOutputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":           map[string]any{"type": "string"},
			"old_line_count": map[string]any{"type": "integer"},
			"new_line_count": map[string]any{"type": "integer"},
			"line_delta":     map[string]any{"type": "integer"},
			"size_in_bytes":  map[string]any{"type": "integer"},
		},
		"required": []string{"path", "old_line_count", "new_line_count", "line_delta", "size_in_bytes"},
	}
}
