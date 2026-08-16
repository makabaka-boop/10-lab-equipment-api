# Official Go image with the complete toolchain.
FROM golang:1.22.12

WORKDIR /app

# Download dependencies while building so the container can build offline.
COPY go.mod go.sum ./
RUN go mod download

# Copy the complete task workspace and verify that the fixed code builds.
COPY . .
RUN go build ./...

# Keep the Go toolchain available for interactive evaluation.
CMD ["bash"]
