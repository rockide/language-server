package handlers

import (
	"slices"
	"strings"

	mapset "github.com/deckarep/golang-set/v2"
	"github.com/rockide/language-server/core"
	"github.com/rockide/language-server/internal/jsonc"
	"github.com/rockide/language-server/internal/semtok"
	"github.com/rockide/language-server/internal/textdocument"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

const defaultScope = "__default__"

type JsonContext struct {
	URI           uri.URI
	NodeValue     string
	GetPath       func() jsonc.Path
	GetParentNode func() *jsonc.Node
	GetRootNode   func() *jsonc.Node
}

type BindingKind uint8

const (
	Definition BindingKind = iota
	References
)

type JsonEntry struct {
	Kind          BindingKind
	Binding       *core.SymbolBinding
	Path          []core.JsonPath
	Matcher       func(ctx *JsonContext) bool
	Transform     func(value string) string
	DisableRename bool
	// Filter completions to only show undeclared reference
	FilterDiff bool
	// Function to set the scope key. If omitted will use the `defaultScope` value
	ScopeKey func(ctx *JsonContext) string
	// Overrides the default Definition method
	DefinitionOverride func(ctx *JsonContext) []core.Symbol
	// Overrides the default References method
	ReferencesOverride func(ctx *JsonContext) []core.Symbol
}

func (e *JsonEntry) store() *core.SymbolStore {
	if e.Binding == nil {
		return nil
	}
	switch e.Kind {
	case Definition:
		return e.Binding.Definition
	case References:
		return e.Binding.References
	default:
		return nil
	}
}

func (e *JsonEntry) hasSymbols() bool {
	return e.Binding != nil || e.DefinitionOverride != nil || e.ReferencesOverride != nil
}

// Definition returns the declarations. Defaults to Binding.Definition.
func (e *JsonEntry) Definition(ctx *JsonContext) []core.Symbol {
	if e.DefinitionOverride != nil {
		return e.DefinitionOverride(ctx)
	}
	if e.Binding == nil {
		return nil
	}
	return e.Binding.Definition.Get()
}

// References returns the usages. Defaults to Binding.References.
func (e *JsonEntry) References(ctx *JsonContext) []core.Symbol {
	if e.ReferencesOverride != nil {
		return e.ReferencesOverride(ctx)
	}
	if e.Binding == nil {
		return nil
	}
	return e.Binding.References.Get()
}

type JsonHandler struct {
	Workspace               *core.Workspace
	Pattern                 core.Pattern
	PathStore               *core.PathStore
	Entries                 []JsonEntry
	MolangLocations         []core.JsonPath
	MolangSemanticLocations []core.JsonPath
	CommandEntry            JsonCommandEntry
}

type SlashMode uint8

const (
	SlashAlways SlashMode = iota
	SlashOptional
	SlashNever
)

func (m SlashMode) matches(value string) bool {
	hasSlash := strings.HasPrefix(value, "/")
	switch m {
	case SlashAlways:
		return hasSlash
	case SlashOptional:
		return true
	case SlashNever:
		return !hasSlash
	default:
		return false
	}
}

type JsonCommandEntry struct {
	Path      []core.JsonPath
	SlashMode SlashMode
	Handler   *CommandHandler
}

func (j *JsonHandler) molang() *MolangHandler {
	return &MolangHandler{Workspace: j.Workspace}
}

func (j *JsonHandler) GetPattern() core.Pattern {
	return j.Pattern
}

func (j *JsonHandler) Parse(uri uri.URI) error {
	if j.PathStore != nil {
		j.PathStore.Insert(j.Workspace, j.Pattern, uri)
	}
	document, err := j.Workspace.Documents.GetOrReadFile(uri)
	if err != nil {
		return err
	}
	return j.ParseDocument(document)
}

func (j *JsonHandler) ParseDocument(document *textdocument.TextDocument) error {
	root, _ := jsonc.ParseTree(document.GetText(), nil)

	for _, entry := range j.CommandEntry.Path {
		for _, node := range entry.GetNodes(root) {
			nodeValue, ok := node.Value.(string)
			if !ok {
				continue
			}
			if !j.CommandEntry.SlashMode.matches(nodeValue) {
				continue
			}
			r := protocol.Range{
				Start: document.PositionAt(node.Offset + 1),
				End:   document.PositionAt(node.Offset + node.Length - 1),
			}
			virtualDocument := document.CreateVirtualDocument(r)
			j.CommandEntry.Handler.ParseDocument(virtualDocument)
		}
	}

	for _, entry := range j.Entries {
		store := entry.store()
		if store == nil {
			continue
		}
		for _, jsonPath := range entry.Path {
			for _, node := range jsonPath.GetNodes(root) {
				nodeValue, ok := node.Value.(string)
				if !ok {
					continue
				}
				ctx := JsonContext{
					URI:       document.URI,
					NodeValue: nodeValue,
					GetPath: func() jsonc.Path {
						return jsonc.GetNodePath(node)
					},
					GetParentNode: func() *jsonc.Node {
						path := jsonc.GetNodePath(node)
						return jsonc.FindNodeAtLocation(root, path[:len(path)-1])
					},
					GetRootNode: func() *jsonc.Node {
						return root
					},
				}
				if entry.Matcher != nil && !entry.Matcher(&ctx) {
					continue
				}
				if entry.Transform != nil {
					nodeValue = entry.Transform(nodeValue)
				}
				scope := defaultScope
				if entry.ScopeKey != nil {
					scope = entry.ScopeKey(&ctx)
				}
				store.Insert(scope, core.Symbol{
					Value: nodeValue,
					URI:   document.URI,
					Range: &protocol.Range{
						Start: document.PositionAt(node.Offset + 1),
						End:   document.PositionAt(node.Offset + node.Length - 1),
					},
				})
			}
		}
	}
	return nil
}

func (j *JsonHandler) Delete(uri uri.URI) {
	if j.CommandEntry.Handler != nil {
		j.CommandEntry.Handler.Delete(uri)
	}
	for _, entry := range j.Entries {
		if store := entry.store(); store != nil {
			store.Delete(uri)
		}
	}
}

func (j *JsonHandler) prepareContext(document *textdocument.TextDocument, location *jsonc.Location) (*JsonEntry, *JsonContext) {
	var nodeValue string
	if node := location.PreviousNode; node != nil {
		nodeValue, _ = node.Value.(string)
	}
	params := JsonContext{
		URI:       document.URI,
		NodeValue: nodeValue,
		GetPath: func() jsonc.Path {
			return location.Path
		},
		GetParentNode: func() *jsonc.Node {
			root, _ := jsonc.ParseTree(document.GetText(), nil)
			path := location.Path
			return jsonc.FindNodeAtLocation(root, path[:len(path)-1])
		},
		GetRootNode: func() *jsonc.Node {
			root, _ := jsonc.ParseTree(document.GetText(), nil)
			return root
		},
	}
	for _, entry := range j.Entries {
		for _, jsonPath := range entry.Path {
			if jsonPath.IsKey == location.IsAtPropertyKey && location.Path.Matches(jsonPath.Path) {
				if entry.Matcher == nil || entry.Matcher(&params) {
					return &entry, &params
				}
			}
		}
	}
	return nil, nil
}

func (j *JsonHandler) isMolangLocation(location *jsonc.Location) bool {
	if location.IsAtPropertyKey || location.PreviousNode == nil {
		return false
	}
	nodeValue, ok := location.PreviousNode.Value.(string)
	if !ok {
		return false
	}
	if len(nodeValue) > 0 {
		if nodeValue[0] == '@' || nodeValue[0] == '/' {
			return false
		}
	}
	if j.MolangLocations != nil {
		for _, jsonPath := range j.MolangLocations {
			if location.Path.Matches(jsonPath.Path) {
				return true
			}
		}
	}
	return false
}

func (j *JsonHandler) isMolangSemanticLocation(location *jsonc.Location) bool {
	if location.IsAtPropertyKey || location.PreviousNode == nil {
		return false
	}
	if j.MolangSemanticLocations != nil {
		for _, jsonPath := range j.MolangSemanticLocations {
			if location.Path.Matches(jsonPath.Path) {
				return true
			}
		}
	}
	return j.isMolangLocation(location)
}

func (j *JsonHandler) commandEntry(location *jsonc.Location) *JsonCommandEntry {
	if location.IsAtPropertyKey || location.PreviousNode == nil {
		return nil
	}
	nodeValue, ok := location.PreviousNode.Value.(string)
	if !ok {
		return nil
	}
	for _, jsonPath := range j.CommandEntry.Path {
		if location.Path.Matches(jsonPath.Path) {
			slashOk := j.CommandEntry.SlashMode.matches(nodeValue)
			quickEventOk := j.CommandEntry.Handler.Parser.QuickEvent() && strings.HasPrefix(nodeValue, "@")
			if !slashOk && !quickEventOk {
				return nil
			}
			return &j.CommandEntry
		}
	}
	return nil
}

func (j *JsonHandler) Completions(document *textdocument.TextDocument, position protocol.Position) []protocol.CompletionItem {
	offset := document.OffsetAt(position)
	location := jsonc.GetLocation(document.GetText(), offset)
	node := location.PreviousNode

	res := []protocol.CompletionItem{}
	if entry := j.commandEntry(location); entry != nil {
		docRange := protocol.Range{
			Start: document.PositionAt(node.Offset + 1),
			End:   document.PositionAt(node.Offset + node.Length - 1),
		}
		doc := document.CreateVirtualDocument(docRange)
		return entry.Handler.Completions(doc, position)
	}
	if j.isMolangLocation(location) {
		docRange := protocol.Range{
			Start: document.PositionAt(node.Offset + 1),
			End:   document.PositionAt(node.Offset + node.Length - 1),
		}
		if isInside(docRange, position) {
			doc := document.CreateVirtualDocument(docRange)
			res = j.molang().Completions(doc, position)
		}
	}
	entry, ctx := j.prepareContext(document, location)
	if entry == nil {
		return res
	}

	// Declarations complete from usages, usages complete from declarations
	source, refs := entry.Definition, entry.References
	if entry.Kind == Definition {
		source, refs = entry.References, entry.Definition
	}
	var items []core.Symbol
	if entry.FilterDiff {
		items = difference(j.Workspace, j.Pattern, source(ctx), refs(ctx))
	} else {
		items = source(ctx)
	}

	set := mapset.NewThreadUnsafeSet[string]()
	if entry.Binding != nil && entry.Binding.VanillaData != nil {
		set = entry.Binding.VanillaData.Clone()
	}

	for _, item := range items {
		if set.ContainsOne(item.Value) {
			continue
		}
		set.Add(item.Value)
		value := `"` + item.Value + `"`
		completion := protocol.CompletionItem{
			Label: value,
		}
		if node != nil {
			completion.TextEdit = &protocol.TextEdit{
				Range: protocol.Range{
					Start: document.PositionAt(node.Offset),
					End:   document.PositionAt(node.Offset + node.Length),
				},
				NewText: value,
			}
		}
		res = append(res, completion)
	}
	return res
}

func (j *JsonHandler) Definitions(document *textdocument.TextDocument, position protocol.Position) []protocol.LocationLink {
	offset := document.OffsetAt(position)
	location := jsonc.GetLocation(document.GetText(), offset)
	node := location.PreviousNode
	if node == nil {
		return nil
	}

	res := []protocol.LocationLink{}
	if entry := j.commandEntry(location); entry != nil {
		docRange := protocol.Range{
			Start: document.PositionAt(node.Offset + 1),
			End:   document.PositionAt(node.Offset + node.Length - 1),
		}
		doc := document.CreateVirtualDocument(docRange)
		res = entry.Handler.Definitions(doc, position)
	}
	if j.isMolangLocation(location) {
		doc := document.CreateVirtualDocument(protocol.Range{
			Start: document.PositionAt(node.Offset + 1),
			End:   document.PositionAt(node.Offset + node.Length - 1),
		})
		res = slices.Concat(res, j.molang().Definitions(doc, position))
	}
	entry, ctx := j.prepareContext(document, location)
	if entry == nil {
		return res
	}

	nodeValue, ok := node.Value.(string)
	if !ok {
		return res
	}
	nodeRange := protocol.Range{
		Start: document.PositionAt(node.Offset),
		End:   document.PositionAt(node.Offset + node.Length),
	}
	if entry.Kind == Definition && entry.Binding != nil {
		return append(res, protocol.LocationLink{
			OriginSelectionRange: &nodeRange,
			TargetURI:            document.URI,
			TargetRange:          nodeRange,
			TargetSelectionRange: nodeRange,
		})
	}
	if entry.Transform != nil {
		nodeValue = entry.Transform(nodeValue)
	}

	for _, item := range entry.Definition(ctx) {
		if item.Value != nodeValue {
			continue
		}
		location := protocol.LocationLink{
			OriginSelectionRange: &nodeRange,
			TargetURI:            item.URI,
		}
		if item.Range != nil {
			location.TargetRange = *item.Range
			location.TargetSelectionRange = *item.Range
		}
		res = append(res, location)
	}
	return res
}

func (j *JsonHandler) References(document *textdocument.TextDocument, position protocol.Position, includeDeclaration bool) []protocol.Location {
	offset := document.OffsetAt(position)
	location := jsonc.GetLocation(document.GetText(), offset)
	node := location.PreviousNode
	if node == nil {
		return nil
	}

	res := []protocol.Location{}
	if entry := j.commandEntry(location); entry != nil {
		docRange := protocol.Range{
			Start: document.PositionAt(node.Offset + 1),
			End:   document.PositionAt(node.Offset + node.Length - 1),
		}
		doc := document.CreateVirtualDocument(docRange)
		res = entry.Handler.References(doc, position, includeDeclaration)
	}
	if j.isMolangLocation(location) {
		doc := document.CreateVirtualDocument(protocol.Range{
			Start: document.PositionAt(node.Offset + 1),
			End:   document.PositionAt(node.Offset + node.Length - 1),
		})
		res = slices.Concat(res, j.molang().References(doc, position, includeDeclaration))
	}
	entry, ctx := j.prepareContext(document, location)
	if entry == nil {
		return res
	}

	nodeValue, ok := node.Value.(string)
	if !ok {
		return res
	}
	if entry.Transform != nil {
		nodeValue = entry.Transform(nodeValue)
	}

	symbols := entry.References(ctx)
	if includeDeclaration {
		symbols = slices.Concat(entry.Definition(ctx), symbols)
	}
	for _, item := range symbols {
		if item.Value != nodeValue {
			continue
		}
		location := protocol.Location{
			URI: item.URI,
		}
		if item.Range != nil {
			location.Range = *item.Range
		}
		res = append(res, location)
	}
	return res
}

func (j *JsonHandler) PrepareRename(document *textdocument.TextDocument, position protocol.Position) *protocol.PrepareRenamePlaceholder {
	offset := document.OffsetAt(position)
	location := jsonc.GetLocation(document.GetText(), offset)
	node := location.PreviousNode
	if node == nil {
		return nil
	}

	if entry := j.commandEntry(location); entry != nil {
		docRange := protocol.Range{
			Start: document.PositionAt(node.Offset + 1),
			End:   document.PositionAt(node.Offset + node.Length - 1),
		}
		doc := document.CreateVirtualDocument(docRange)
		return entry.Handler.PrepareRename(doc, position)
	}

	entry, _ := j.prepareContext(document, location)
	if entry == nil || !entry.hasSymbols() || entry.DisableRename {
		return nil
	}
	// TODO: Support renaming entry that uses transform
	if entry.Transform != nil {
		return nil
	}

	start := node.Offset + 1
	end := node.Offset + node.Length - 1
	return &protocol.PrepareRenamePlaceholder{
		Range: protocol.Range{
			Start: document.PositionAt(start),
			End:   document.PositionAt(end),
		},
		Placeholder: document.GetText()[start:end],
	}
}

func (j *JsonHandler) Rename(document *textdocument.TextDocument, position protocol.Position, newName string) *protocol.WorkspaceEdit {
	offset := document.OffsetAt(position)
	location := jsonc.GetLocation(document.GetText(), offset)
	node := location.PreviousNode
	if node == nil {
		return nil
	}

	if entry := j.commandEntry(location); entry != nil {
		docRange := protocol.Range{
			Start: document.PositionAt(node.Offset + 1),
			End:   document.PositionAt(node.Offset + node.Length - 1),
		}
		doc := document.CreateVirtualDocument(docRange)
		return entry.Handler.Rename(doc, position, newName)
	}

	entry, ctx := j.prepareContext(document, location)
	if entry == nil || entry.DisableRename {
		return nil
	}

	changes := make(map[uri.URI][]protocol.TextEdit)
	for _, item := range slices.Concat(entry.Definition(ctx), entry.References(ctx)) {
		if item.Value != node.Value {
			continue
		}
		edit := protocol.TextEdit{
			NewText: newName,
			Range:   *item.Range,
		}
		changes[item.URI] = append(changes[item.URI], edit)
	}
	return &protocol.WorkspaceEdit{Changes: changes}
}

func (j *JsonHandler) Hover(document *textdocument.TextDocument, position protocol.Position) *protocol.Hover {
	offset := document.OffsetAt(position)
	location := jsonc.GetLocation(document.GetText(), offset)
	node := location.PreviousNode
	if entry := j.commandEntry(location); entry != nil {
		docRange := protocol.Range{
			Start: document.PositionAt(node.Offset + 1),
			End:   document.PositionAt(node.Offset + node.Length - 1),
		}
		doc := document.CreateVirtualDocument(docRange)
		return entry.Handler.Hover(doc, position)
	}
	if j.isMolangLocation(location) {
		docRange := protocol.Range{
			Start: document.PositionAt(node.Offset + 1),
			End:   document.PositionAt(node.Offset + node.Length - 1),
		}
		doc := document.CreateVirtualDocument(docRange)
		return j.molang().Hover(doc, position)
	}
	return nil
}

func (j *JsonHandler) SignatureHelp(document *textdocument.TextDocument, position protocol.Position) *protocol.SignatureHelp {
	offset := document.OffsetAt(position)
	location := jsonc.GetLocation(document.GetText(), offset)
	node := location.PreviousNode
	if entry := j.commandEntry(location); entry != nil {
		docRange := protocol.Range{
			Start: document.PositionAt(node.Offset + 1),
			End:   document.PositionAt(node.Offset + node.Length - 1),
		}
		doc := document.CreateVirtualDocument(docRange)
		return entry.Handler.SignatureHelp(doc, position)
	}
	if j.isMolangLocation(location) {
		docRange := protocol.Range{
			Start: document.PositionAt(node.Offset + 1),
			End:   document.PositionAt(node.Offset + node.Length - 1),
		}
		doc := document.CreateVirtualDocument(docRange)
		return j.molang().SignatureHelp(doc, position)
	}
	return nil
}

func (j *JsonHandler) SemanticTokens(document *textdocument.TextDocument) *protocol.SemanticTokens {
	tokens := []semtok.Token{}

	molangRanges := []protocol.Range{}
	jsonc.Visit(document.GetText(), &jsonc.Visitor{
		OnLiteralValue: func(value any, offset, length, startLine, startCharacter uint32, pathSupplier func() jsonc.Path) {
			text, ok := value.(string)
			if !ok || len(text) == 0 {
				return
			}
			location := jsonc.Location{
				Path: pathSupplier(),
				PreviousNode: &jsonc.Node{
					Type:   jsonc.NodeTypeString,
					Value:  value,
					Offset: offset,
					Length: length,
				},
			}
			if entry := j.commandEntry(&location); entry != nil {
				startOffset := offset + 1
				endOffset := offset + length - 1
				r := protocol.Range{
					Start: document.PositionAt(startOffset),
					End:   document.PositionAt(endOffset),
				}
				virtualDocument := document.CreateVirtualDocument(r)
				tokens = append(tokens, entry.Handler.ComputeSemanticTokens(virtualDocument)...)
				return
			}
			if j.isMolangSemanticLocation(&location) {
				molangRanges = append(molangRanges, protocol.Range{
					Start: document.PositionAt(offset + 1),
					End:   document.PositionAt(offset + length - 1),
				})
			}
		},
	}, nil)
	molangDocument := document.CreateVirtualDocument(molangRanges...)
	tokens = append(tokens, j.molang().ComputeSemanticTokens(molangDocument)...)

	return &protocol.SemanticTokens{
		Data: semtok.Encode(tokens, tokenType, tokenModifier),
	}
}
