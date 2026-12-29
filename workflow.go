package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
)

type ComfyFormat int

const (
	Unknown ComfyFormat = iota
	API
	GUI // GUI is unsuitable for sending over /prompt endpoint
)

type ComfyWorkflow struct {
	Raw         map[string]any
	Nodes       map[string]ComfyNode
	NodesSynced bool
	// envelope holds the original top-level document when the input was a
	// ComfyUI /prompt request body ({"prompt": {<nodes>}, ...}) rather than a
	// bare API workflow. Raw then points at the inner node map and WriteOut
	// re-wraps, so the file round-trips unchanged apart from the edit itself.
	envelope    map[string]any
	envelopeKey string
}

func OpenComfyWorkflow(reader io.Reader) (ComfyWorkflow, error) {
	var result ComfyWorkflow
	var err error

	decoder := json.NewDecoder(reader)
	// Avoid losing precision especially for > 2^53 seeds.
	decoder.UseNumber()
	if err := decoder.Decode(&result.Raw); err != nil {
		return result, err
	}

	if inner, ok := unwrapPromptEnvelope(result.Raw); ok {
		result.envelope = result.Raw
		result.envelopeKey = "prompt"
		result.Raw = inner
	}

	switch CheckFormat(result.Raw) {
	case GUI:
		return result, errors.New("Detected GUI format, this is not gonna work for API")
	case Unknown:
		return result, errors.New("Unknown format. Either new ComfyUI format that is not supported or corrupted file.")
	}
	result.Nodes, err = ParseNodesMap(result.Raw)
	result.NodesSynced = true
	if err != nil {
		return result, err
	}
	return result, nil
}

// unwrapPromptEnvelope detects a ComfyUI /prompt request body, where the node
// map is nested under a top-level "prompt" key alongside request metadata like
// client_id. The nested value must itself look like an API workflow; that
// disambiguates the envelope from an ordinary node whose id happens to be
// "prompt" (whose value would be a node map, not a map of nodes).
func unwrapPromptEnvelope(raw map[string]any) (map[string]any, bool) {
	inner, err := extractMap(raw, "prompt")
	if err != nil {
		return nil, false
	}
	if CheckFormat(inner) != API {
		return nil, false
	}
	return inner, true
}

func (c ComfyWorkflow) ResolveRole(role string) ([]InputRef, error) {
	if refs := c.markedRefs(role); len(refs) > 0 {
		return refs, nil // user-marked refs
	}
	return findByRole(c, role)
}

func (c ComfyWorkflow) markedRefs(role string) []InputRef {
	var refs []InputRef
	for id, node := range c.Nodes {
		if node.MarkerRole != role {
			continue
		}
		t := node.Inputs[node.MarkerInput].Type
		refs = append(refs, InputRef{nodeId: id, inputId: node.MarkerInput, inputType: t})
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].nodeId < refs[j].nodeId })
	return refs
}

func (c ComfyWorkflow) Resolve(inputRef InputRef) (any, error) {
	if !c.NodesSynced {
		return nil, fmt.Errorf("The parsed nodes are not synced to current version.")
	}
	node, found := c.Nodes[inputRef.nodeId]
	if !found {
		return nil, fmt.Errorf("Invalid InputRef, %s node not found in workflow.", inputRef.nodeId)
	}
	input, found := node.Inputs[inputRef.inputId]
	if !found {
		return nil, fmt.Errorf("Invalid InputRef, %s node does not have %s input.", inputRef.nodeId, inputRef.inputId)
	}
	if input.Type != inputRef.inputType {
		return nil, fmt.Errorf("Invalid InputRef, %s->%s input type mismatch: %v (expected) vs %v.",
			inputRef.nodeId, inputRef.inputId, inputRef.inputType, input.Type)
	}
	switch input.Type {
	case ComfyNumberInput:
		return input.Number, nil
	case ComfyTextInput:
		return input.Text, nil
	case ComfyBoolInput:
		return input.Bool, nil
	case ComfyNodeRef:
		return fmt.Sprintf("[Node: %s, Output %d]", input.OutputPtr.NodeRef, input.OutputPtr.OutputIdx), nil
	}
	return nil, errors.New("Unknown node type!")
}

func (c ComfyWorkflow) resolveClass(nodeId string) string {
	// Returns "" for an unknown node.
	return c.Nodes[nodeId].ClassType
}

func (cw *ComfyWorkflow) SetString(inputRef InputRef, value string) error {
	inputMap, err := cw.getRawInputMap(inputRef)
	if err != nil {
		return err
	}
	inputMap[inputRef.inputId] = value
	cw.NodesSynced = false
	return nil
}

func (cw *ComfyWorkflow) SetInt(inputRef InputRef, value int64) error {
	return cw.setNumber(inputRef, json.Number(strconv.FormatInt(value, 10)))
}

func (cw *ComfyWorkflow) setNumber(inputRef InputRef, value json.Number) error {
	inputMap, err := cw.getRawInputMap(inputRef)
	if err != nil {
		return err
	}
	inputMap[inputRef.inputId] = value
	cw.NodesSynced = false
	return nil
}

func (cw *ComfyWorkflow) SetBool(inputRef InputRef, value bool) error {
	inputMap, err := cw.getRawInputMap(inputRef)
	if err != nil {
		return err
	}
	inputMap[inputRef.inputId] = value
	cw.NodesSynced = false
	return nil
}

func (cw ComfyWorkflow) FindRole(role string) (string, error) {
	if !cw.NodesSynced {
		return "", fmt.Errorf("The parsed nodes are not synced to current version.")
	}
	for k, node := range cw.Nodes {
		if node.MarkerRole == role {
			return k, nil
		}
	}
	return "", nil
}

func (cw ComfyWorkflow) FindAllMarkedRoles() ([]string, error) {
	res := []string{}
	if !cw.NodesSynced {
		return []string{}, fmt.Errorf("The parsed nodes are not synced to current version.")
	}
	for _, node := range cw.Nodes {
		if node.MarkerRole != "" {
			res = append(res, node.MarkerRole)
		}
	}
	return res, nil
}

// markerRole is a (role, nodeID) pair for the nodes that carry a marker.
type markerRole struct {
	role   string
	nodeId string
}

// markerLocations returns every marked node, sorted by role then node id.
// It is the single source of truth for "which node carries a role", used by
// mark -d (delete) and by DetectMarkerConflicts (duplicate detection).
func (cw ComfyWorkflow) markerLocations() []markerRole {
	var res []markerRole
	for id, node := range cw.Nodes {
		if node.MarkerRole != "" {
			res = append(res, markerRole{role: node.MarkerRole, nodeId: id})
		}
	}
	sort.Slice(res, func(i, j int) bool {
		if res[i].role != res[j].role {
			return res[i].role < res[j].role
		}
		return res[i].nodeId < res[j].nodeId
	})
	return res
}

// MarkerConflict is a single uniqueness violation found by
// DetectMarkerConflicts.
type MarkerConflict struct {
	Role     string
	Nodes    []string // sorted, len > 1 when a role is marked in multiple places
	Dangling string   // node whose marker points at a missing role/input
}

// DetectMarkerConflicts scans the whole file for marker uniqueness problems:
// a role marked on more than one node, and markers whose target input no
// longer exists. Fixing them is an explicit `mark -d <role>` (or -f move).
func (cw ComfyWorkflow) DetectMarkerConflicts() ([]MarkerConflict, error) {
	if !cw.NodesSynced {
		return nil, fmt.Errorf("The parsed nodes are not synced to current version.")
	}
	byRole := make(map[string][]string)
	var dangling []MarkerConflict
	for id, node := range cw.Nodes {
		if node.MarkerRole == "" {
			continue
		}
		if node.MarkerInput != "" {
			if _, ok := node.Inputs[node.MarkerInput]; !ok {
				dangling = append(dangling, MarkerConflict{Role: node.MarkerRole, Dangling: id})
				continue
			}
		}
		byRole[node.MarkerRole] = append(byRole[node.MarkerRole], id)
	}
	var res []MarkerConflict
	for role, nodes := range byRole {
		if len(nodes) < 2 {
			continue
		}
		sort.Strings(nodes)
		res = append(res, MarkerConflict{Role: role, Nodes: nodes})
	}
	sort.Slice(res, func(i, j int) bool { return res[i].Role < res[j].Role })
	return append(res, dangling...), nil
}

// DeleteRole clears the marker from every node that carries the given role,
// returning the number of markers removed (0 if the role was not marked).
func (cw *ComfyWorkflow) DeleteRole(role string) (int, error) {
	var removed int
	for _, m := range cw.markerLocations() {
		if m.role != role {
			continue
		}
		if err := cw.ClearMark(m.nodeId); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// ClearMark removes the comfyctl marker (if any) from a node.
func (cw *ComfyWorkflow) ClearMark(nodeId string) error {
	nodeRawMap, err := cw.getRawNodeIdMap(nodeId)
	if err != nil {
		return fmt.Errorf("Unable to locate the node to clear [%s]: %v", nodeId, err)
	}
	metaMapRaw, found := nodeRawMap["_meta"]
	if !found {
		return nil // no _meta, nothing to clear
	}
	metaMapRawMap, ok := metaMapRaw.(map[string]any)
	if !ok {
		return fmt.Errorf("Workflow error: the _meta attribute of node %s is not a JSON map", nodeId)
	}
	delete(metaMapRawMap, "comfyctl")
	cw.NodesSynced = false
	return nil
}

func (cw *ComfyWorkflow) MarkRole(inputRef InputRef, role string) error {
	nodeRawMap, err := cw.getRawNodeIdMap(inputRef.nodeId)
	if err != nil {
		return fmt.Errorf("Unable to locate the node to mark [%s]: %v", inputRef.nodeId, err)
	}
	// check if inputId exists
	_, err = cw.getRawInputMap(inputRef)
	if err != nil {
		return fmt.Errorf("Unable to locate input in the node [%s:%s]: %v", inputRef.nodeId,
			inputRef.inputId, err)
	}
	metaMapRaw, found := nodeRawMap["_meta"]
	if !found {
		nodeRawMap["_meta"] = make(map[string]any)
		metaMapRaw = nodeRawMap["_meta"]
	}
	metaMapRawMap, ok := metaMapRaw.(map[string]any)
	if !ok {
		return fmt.Errorf("Workflow error: the _meta attribute of node %s is not a JSON map", inputRef.nodeId)
	}
	metaMapRawMap["comfyctl"] = map[string]any{"role": role, "input": inputRef.inputId}
	cw.NodesSynced = false
	return nil
}

func (cw ComfyWorkflow) getRawNodeIdMap(nodeId string) (map[string]any, error) {
	nodeRaw, found := cw.Raw[nodeId]
	if !found {
		return nil, fmt.Errorf("Internal error. Node %s not found in raw maps.", nodeId)
	}
	nodeRawMap, ok := nodeRaw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("Internal error. Node %s is not structured as map in raw format.", nodeId)
	}
	return nodeRawMap, nil
}

func (cw ComfyWorkflow) getRawInputMap(inputRef InputRef) (map[string]any, error) {
	nodeRawMap, err := cw.getRawNodeIdMap(inputRef.nodeId)
	if err != nil {
		return nil, err
	}
	inputMapRaw, found := nodeRawMap["inputs"]
	if !found {
		return nil, fmt.Errorf("Internal error. Node %s has no 'inputs' in raw format.", inputRef.nodeId)
	}
	inputMapRawMap, ok := inputMapRaw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("Internal error. Node %s['inputs'] is not structured as map in raw format.", inputRef.nodeId)
	}
	_, found = inputMapRawMap[inputRef.inputId]
	if !found {
		return nil, fmt.Errorf("Internal error. Node %s has no %s input in raw format.",
			inputRef.nodeId, inputRef.inputId)
	}
	return inputMapRawMap, nil
}

func (cw ComfyWorkflow) WriteOut(writer io.Writer) error {
	out := cw.Raw
	if cw.envelope != nil {
		cw.envelope[cw.envelopeKey] = cw.Raw
		out = cw.envelope
	}
	encoder := json.NewEncoder(writer)
	// pretty printing
	encoder.SetIndent("", "    ")
	return encoder.Encode(out)
}

// Node
type ComfyNode struct {
	Inputs      map[string]ComfyNodeInput
	ClassType   string
	Title       string
	MarkerRole  string
	MarkerInput string
}

// one-of
type ComfyNodeInputType int

const (
	UnknownNodeInputType ComfyNodeInputType = iota
	ComfyNumberInput
	ComfyTextInput
	ComfyBoolInput
	ComfyNodeRef
)

type ComfyNodeInput struct {
	Type      ComfyNodeInputType
	Number    json.Number
	Text      string
	Bool      bool
	OutputPtr ComfyNodeOutput
}

type ComfyNodeOutput struct {
	NodeRef   string
	OutputIdx int64
}

type InputRef struct {
	nodeId    string
	inputId   string
	inputType ComfyNodeInputType
}
