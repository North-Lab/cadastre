// Command document writes the API's OpenAPI document to the file it is given.
package main

import (
	"log"
	"os"

	"github.com/North-Lab/cadastre/internal/api"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: document FILE")
	}
	document, err := api.Document()
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(os.Args[1], document, 0o644); err != nil {
		log.Fatal(err)
	}
}
