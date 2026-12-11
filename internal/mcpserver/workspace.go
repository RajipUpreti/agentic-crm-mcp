package mcpserver

import (
	"context"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mandala-crm/mandala/internal/workspace"
)

type SearchWorkspaceMessagesInput struct {
	Query string `json:"query" jsonschema:"Gmail search query (not logged or retained)"`
	Limit int32  `json:"limit,omitempty" jsonschema:"Maximum results (default 5, max 10)"`
}

type SearchWorkspaceMessagesOutput struct {
	Messages []workspace.MessageMetadata `json:"messages"`
}

func (s *service) searchWorkspaceMessages(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	in SearchWorkspaceMessagesInput,
) (*mcp.CallToolResult, SearchWorkspaceMessagesOutput, error) {
	principal, err := requirePrincipal(ctx)
	if err != nil {
		return nil, SearchWorkspaceMessagesOutput{}, err
	}
	if s.workspace == nil {
		return nil, SearchWorkspaceMessagesOutput{}, workspace.ErrNotConfigured
	}
	credentials, ok := workspace.CredentialsFromContext(ctx)
	if !ok {
		return nil, SearchWorkspaceMessagesOutput{}, workspace.ErrMissingCredential
	}
	messages, err := s.workspace.SearchMessages(ctx, principal, credentials, in.Query, in.Limit)
	if err != nil {
		if errors.Is(err, workspace.ErrNotConfigured) ||
			errors.Is(err, workspace.ErrMissingCredential) ||
			errors.Is(err, workspace.ErrInvalidAssertion) ||
			errors.Is(err, workspace.ErrProviderRequest) ||
			errors.Is(err, workspace.ErrInvalidQuery) ||
			errors.Is(err, workspace.ErrInvalidLimit) {
			return nil, SearchWorkspaceMessagesOutput{}, err
		}
		return nil, SearchWorkspaceMessagesOutput{}, errors.New("workspace search failed")
	}
	if messages == nil {
		messages = []workspace.MessageMetadata{}
	}
	return nil, SearchWorkspaceMessagesOutput{Messages: messages}, nil
}
