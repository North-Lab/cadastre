package api

import (
	"net/http"
	"reflect"
	"strconv"

	"github.com/danielgtaylor/huma/v2"
)

func newOperation(id, method, path, summary, tag string, statuses ...int) huma.Operation {
	return huma.Operation{
		OperationID: id, Method: method, Path: path, Summary: summary, Tags: []string{tag},
		Errors: statuses,
	}
}

func described(o huma.Operation, description string) huma.Operation {
	o.Description = description
	return o
}

// creation documents an operation that creates a T, or finds the same one.
func creation[T any](api huma.API, o huma.Operation) huma.Operation {
	o.DefaultStatus = http.StatusCreated
	o.Description = "Repeating the request changes nothing, and answers 200 with the object that exists. A different object of the same name, or one of another owner, is a conflict."
	o.Responses = map[string]*huma.Response{strconv.Itoa(http.StatusOK): {
		Description: "The same object already existed",
		Content:     map[string]*huma.MediaType{"application/json": {Schema: api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[T](), true, "")}},
	}}
	return o
}
