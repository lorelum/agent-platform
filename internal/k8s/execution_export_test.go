package k8s

import "k8s.io/client-go/kubernetes"

// Test-only adapter permits integration tests to exercise the official client-go fake.
func NewExecutionTestClient(clientset kubernetes.Interface) *Client {
	return &Client{clientset: clientset}
}
