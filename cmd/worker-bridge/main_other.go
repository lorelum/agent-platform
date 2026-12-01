//go:build !linux

package main

import "log"

func main() {
	log.Fatal("worker-bridge requires Linux process groups and child reaping")
}
