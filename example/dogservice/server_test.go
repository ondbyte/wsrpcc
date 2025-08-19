package dogservice_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/ondbyte/wsrpcc/example/dogservice"
)

type Dog struct {
	Name  string
	Breed string
	Age   float64
	Id    string
}
type DogServiceServerImpl struct {
	dogs map[string]Dog
}

func (s *DogServiceServerImpl) Add(ctx context.Context, req *dogservice.AddRequest) (*dogservice.AddResponse, error) {
	if req.Name == "" || req.Breed == "" {
		return nil, http.ErrMissingFile
	}
	id := "dog-" + req.Name // Simplified ID generation
	s.dogs[id] = Dog{
		Name:  req.Name,
		Breed: req.Breed,
		Age:   req.Age,
		Id:    id,
	} // Store the dog in the map
	return &dogservice.AddResponse{
		Dog: struct {
			Id string `json:"id,omitempty"`
		}{Id: id},
	}, nil
}
func (s *DogServiceServerImpl) Get(ctx context.Context, req *dogservice.GetRequest) (*dogservice.GetResponse, error) {
	if dog, exists := s.dogs[req.Id]; exists {
		return &dogservice.GetResponse{
			Dog: struct {
				Age   float64 `json:"age,omitempty"`
				Breed string  `json:"breed,omitempty"`
				Id    string  `json:"id,omitempty"`
			}{
				Age:   dog.Age,
				Breed: dog.Breed,
				Id:    dog.Id,
			},
		}, nil
	}
	return nil, fmt.Errorf("dog with ID %s not found", req.Id)
}

func runServer(t *testing.T) {
	go func() {
		http.ListenAndServe(":8080", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			err := dogservice.ServeWS(w, r, &DogServiceServerImpl{dogs: map[string]Dog{}})
			if err != nil {
				t.Errorf("Failed to serve WebSocket: %v", err)
			}
		}))
		t.Log("Server started on :8080")
	}()
}

func TestServer(t *testing.T) {
	runServer(t)
	time.Sleep(2 * time.Second) // Wait for server to start
	ctx := context.Background()
	client, err := dogservice.Dial(ctx, "ws://localhost:8080", nil)
	if err != nil {
		t.Fatalf("Failed to connect to WebSocket: %v", err)
	}
	defer client.Close()
	addReq := &dogservice.AddRequest{
		Name:  "Buddy",
		Breed: "Golden Retriever",
		Age:   3,
	}
	addResp, err := client.Add(ctx, addReq)
	if err != nil {
		t.Fatalf("Add request failed: %v", err)
	}
	if addResp.Dog.Id == "" {
		t.Fatal("Expected non-empty dog ID in response")
	}
	getReq := &dogservice.GetRequest{
		Id: addResp.Dog.Id,
	}
	getResp, err := client.Get(ctx, getReq)
	if err != nil {
		t.Fatalf("Get request failed: %v", err)
	}
	if getResp.Dog.Id != addResp.Dog.Id {
		t.Fatalf("Expected dog ID %s, got %s", addResp.Dog.Id, getResp.Dog.Id)
	}
}
