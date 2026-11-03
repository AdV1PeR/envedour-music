#!/bin/bash

# Ensure dependencies are up to date
echo "📦 Tidy up dependencies..."
go mod tidy

# Build with optimizations
# -s: Omit the symbol table and debug information
# -w: Omit the DWARF symbol table
# GOARCH=arm64: Explicitly target 64-bit ARM architecture (for Orange Pi)
echo "🚀 Building optimized binary for ARM64..."
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -o envedour-music .

echo "✅ Build complete! Run with: ./envedour-music"
