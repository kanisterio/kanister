// Copyright 2026 The Kanister Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package validate

import (
	"fmt"
	"slices"
	"strings"
	"text/template/parse"

	crv1alpha1 "github.com/kanisterio/kanister/pkg/apis/cr/v1alpha1"
)

// CredentialWarnings names the phases of a blueprint that put credentials into a
// command. The command is part of a pod or of a request to the API server, so more
// people can read it than the Secret. It is also changed by special characters in a
// value.
func CredentialWarnings(bp *crv1alpha1.Blueprint) []string {
	warnings := []string{}
	for name, action := range bp.Actions {
		if action == nil {
			continue
		}
		phases := slices.Clone(action.Phases)
		if action.DeferPhase != nil {
			phases = append(phases, *action.DeferPhase)
		}
		for i := range phases {
			var found []string
			for arg, value := range phases[i].Args {
				found = append(found, credentialsInCommands(arg, value)...)
			}
			if len(found) == 0 {
				continue
			}
			slices.Sort(found)
			// The API server advises to keep a warning below 120 characters.
			warnings = append(warnings, fmt.Sprintf("action %s, phase %s: the command contains credentials from %s. StreamBackup avoids this",
				name, phases[i].Name, strings.Join(slices.Compact(found), ", ")))
		}
	}
	slices.Sort(warnings)
	return warnings
}

// credentialsInCommands looks for commands in an argument, such as command,
// backgroundCommand, or those of the containers in podOverride.
func credentialsInCommands(name string, value any) []string {
	var found []string
	switch v := value.(type) {
	case map[string]any:
		for key, field := range v {
			found = append(found, credentialsInCommands(key, field)...)
		}
	case []any:
		for _, item := range v {
			found = append(found, credentialsInCommands(name, item)...)
		}
	case string:
		if name == "args" || strings.HasSuffix(strings.ToLower(name), "command") {
			found = credentialsInTemplate(v)
		}
	}
	return found
}

// credentialsInTemplate returns the fields of a template that hold credentials. A
// template that isn't valid has none. It fails later, with a better message.
func credentialsInTemplate(text string) []string {
	if !strings.Contains(text, "{{") {
		return nil
	}
	tree := parse.New("")
	tree.Mode = parse.SkipFuncCheck
	trees := map[string]*parse.Tree{}
	if _, err := tree.Parse(text, "", "", trees); err != nil {
		return nil
	}
	var found []string
	for _, t := range trees {
		found = append(found, credentialsInNode(t.Root)...)
	}
	return found
}

func credentialsInNode(node parse.Node) []string {
	var found []string
	switch n := node.(type) {
	case *parse.ListNode:
		if n == nil {
			return nil // There is no else.
		}
		for _, child := range n.Nodes {
			found = append(found, credentialsInNode(child)...)
		}
	case *parse.ActionNode:
		return credentialsInNode(n.Pipe)
	case *parse.PipeNode:
		for _, command := range n.Cmds {
			for _, arg := range command.Args {
				found = append(found, credentialsInNode(arg)...)
			}
		}
	case *parse.IfNode:
		// The condition itself isn't printed.
		return append(credentialsInNode(n.List), credentialsInNode(n.ElseList)...)
	case *parse.WithNode:
		return credentialsInBranch(&n.BranchNode)
	case *parse.RangeNode:
		return credentialsInBranch(&n.BranchNode)
	case *parse.ChainNode:
		return credentialsInNode(n.Node)
	case *parse.FieldNode:
		if holdsCredentials(n.Ident) {
			return []string{"." + strings.Join(n.Ident, ".")}
		}
	case *parse.VariableNode:
		// $ is the same as the dot at the start.
		if n.Ident[0] == "$" && holdsCredentials(n.Ident[1:]) {
			return []string{"." + strings.Join(n.Ident[1:], ".")}
		}
	}
	return found
}

func credentialsInBranch(n *parse.BranchNode) []string {
	found := append(credentialsInNode(n.List), credentialsInNode(n.ElseList)...)
	for _, field := range credentialsInNode(n.Pipe) {
		// What the branch prints of a Profile is checked on its own.
		if field != ".Profile" {
			found = append(found, field)
		}
	}
	return found
}

func holdsCredentials(field []string) bool {
	if len(field) == 0 {
		return false
	}
	last := field[len(field)-1]
	if last == "Profile" {
		// This is the whole Profile, with the credentials.
		return true
	}
	if slices.Contains(field, "Credential") {
		return true
	}
	return slices.Contains(field, "Secrets") && last != "Name" && last != "Namespace"
}
