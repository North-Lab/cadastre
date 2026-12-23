package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/North-Lab/cadastre/internal/access"
	"github.com/North-Lab/cadastre/internal/cluster"
	"github.com/North-Lab/cadastre/internal/tokens"
)

const tokensTag = "API tokens"

type APITokenSettings struct {
	Name string `json:"name" minLength:"1" example:"opentofu" doc:"What uses the token. No other token can have the same name."`
	Role string `json:"role" enum:"admin,read-only" doc:"An admin token can do everything. A read-only token can change nothing."`
	// Without a format, because the generated client would turn a date-time into
	// a time.Time and lose how it was written.
	ExpiresAt string `json:"expires_at" example:"2027-01-31T00:00:00Z" doc:"The time from which the token no longer works, in RFC 3339 form."`
}

type APIToken struct {
	ID string `json:"id" doc:"Never changes."`
	APITokenSettings
}

type CreatedAPIToken struct {
	APIToken
	Value string `json:"value" doc:"The secret to send as a bearer token. No other request shows it, and Cadastre keeps only its hash."`
}

type APITokenList struct {
	Tokens []APIToken `json:"tokens" nullable:"false"`
}

type TokenPath struct {
	TokenID string `path:"token_id"`
}

func registerTokens(api huma.API, node *cluster.Node) {
	const (
		tokensURL = "/v1/api-tokens"
		tokenURL  = tokensURL + "/{token_id}"
	)
	operation := func(id, method, path, summary, description string, statuses ...int) huma.Operation {
		return huma.Operation{
			OperationID: id, Method: method, Path: path, Summary: summary, Description: description, Tags: []string{tokensTag}, Errors: statuses,
		}
	}

	registerProtected(api, operation("list-api-tokens", http.MethodGet, tokensURL, "Every API token",
		"Includes the tokens that have expired."),
		func(context.Context, *struct{}) (*body[APITokenList], error) {
			store, err := node.Tokens()
			if err != nil {
				return nil, toHTTP(err)
			}
			list := APITokenList{Tokens: []APIToken{}}
			for _, t := range store.Tokens() {
				list.Tokens = append(list.Tokens, fromToken(t))
			}
			return &body[APITokenList]{list}, nil
		})

	creation := operation("create-api-token", http.MethodPost, tokensURL, "Create an API token",
		"Only this answer has the token's value. Repeating the request is a conflict, because the value cannot be shown again. If the answer was lost, delete the token and create another.",
		http.StatusConflict)
	creation.DefaultStatus = http.StatusCreated
	registerProtected(api, creation,
		func(_ context.Context, in *body[APITokenSettings]) (*body[CreatedAPIToken], error) {
			value := tokens.NewValue()
			wanted := in.Body.toTokens(newID())
			wanted.Hash = access.Hash(value)
			applied, err := node.ChangeTokens(tokens.Change{Operation: tokens.CreateToken, Token: &wanted})
			if err != nil {
				return nil, toHTTP(err)
			}
			return &body[CreatedAPIToken]{CreatedAPIToken{fromToken(*applied.Token), value}}, nil
		})

	registerProtected(api, operation("get-api-token", http.MethodGet, tokenURL, "One API token", "", http.StatusNotFound),
		func(_ context.Context, in *TokenPath) (*body[APIToken], error) {
			store, err := node.Tokens()
			if err != nil {
				return nil, toHTTP(err)
			}
			t, err := store.Token(in.TokenID)
			if err != nil {
				return nil, toHTTP(err)
			}
			return &body[APIToken]{fromToken(t)}, nil
		})

	registerProtected(api, operation("replace-api-token", http.MethodPut, tokenURL, "Replace an API token's settings",
		"The token keeps its value. A new expiry must be in the future; delete the token to revoke it.", http.StatusNotFound, http.StatusConflict),
		func(_ context.Context, in *struct {
			TokenPath
			Body APITokenSettings
		}) (*body[APIToken], error) {
			wanted := in.Body.toTokens(in.TokenID)
			applied, err := node.ChangeTokens(tokens.Change{Operation: tokens.ReplaceToken, Token: &wanted})
			if err != nil {
				return nil, toHTTP(err)
			}
			return &body[APIToken]{fromToken(*applied.Token)}, nil
		})

	registerProtected(api, operation("delete-api-token", http.MethodDelete, tokenURL, "Revoke an API token",
		"The token stops working at once.", http.StatusNotFound),
		func(_ context.Context, in *TokenPath) (*struct{}, error) {
			_, err := node.ChangeTokens(tokens.Change{Operation: tokens.DeleteToken, Token: &tokens.Token{ID: in.TokenID}})
			return nil, toHTTP(err)
		})
}

func (s APITokenSettings) toTokens(id string) tokens.Token {
	return tokens.Token{ID: id, Name: s.Name, Role: access.Role(s.Role), ExpiresAt: s.ExpiresAt}
}

func fromToken(t tokens.Token) APIToken {
	return APIToken{t.ID, APITokenSettings{t.Name, string(t.Role), t.ExpiresAt}}
}
