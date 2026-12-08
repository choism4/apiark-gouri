package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bufbuild/protocompile"
	"github.com/bufbuild/protocompile/linker"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/reflection/grpc_reflection_v1alpha"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

type grpcProtoBundle struct {
	Files    *protoregistry.Files
	Services []GrpcServiceInfo
}

type GrpcLoadProtoArgs struct {
	ConnectionID string `json:"connectionId"`
	ProtoPath    string `json:"protoPath"`
}

type GrpcCallUnaryArgs struct {
	ConnectionID string              `json:"connectionId"`
	Address      string              `json:"address"`
	ServiceName  string              `json:"serviceName"`
	MethodName   string              `json:"methodName"`
	RequestJSON  string              `json:"requestJson"`
	Metadata     []GrpcMetadataEntry `json:"metadata"`
}

type GrpcCallStreamArgs struct {
	ConnectionID string              `json:"connectionId"`
	Address      string              `json:"address"`
	ServiceName  string              `json:"serviceName"`
	MethodName   string              `json:"methodName"`
	MessagesJSON []string            `json:"messagesJson"`
	Metadata     []GrpcMetadataEntry `json:"metadata"`
}

type GrpcDisconnectArgs struct {
	Address string `json:"address"`
}

var grpcJSONMarshaler = protojson.MarshalOptions{
	Multiline:       true,
	Indent:          "  ",
	EmitUnpopulated: false,
}

func (b *MigratedBackend) GrpcLoadProto(ctx context.Context, args GrpcLoadProtoArgs) ([]GrpcServiceInfo, error) {
	p := strings.TrimSpace(args.ProtoPath)
	if p == "" {
		return nil, fmt.Errorf("protoPath is required")
	}

	// Support gRPC Server Reflection via reflect://host:port (or grpc:// / grpcs://)
	if strings.HasPrefix(p, "reflect://") || strings.HasPrefix(p, "grpc://") || strings.HasPrefix(p, "grpcs://") {
		addr := p
		if strings.HasPrefix(addr, "reflect://") {
			addr = strings.TrimPrefix(addr, "reflect://")
		}
		bundle, err := b.reflectGRPCServices(ctx, addr)
		if err != nil {
			return nil, err
		}
		b.grpcMu.Lock()
		b.grpcProtos[args.ConnectionID] = bundle
		b.grpcMu.Unlock()
		return bundle.Services, nil
	}

	info, err := os.Stat(p)
	if err != nil {
		return nil, fmt.Errorf("proto file not found: %s: %w", p, err)
	}

	var importRoot string
	var targets []string
	if info.IsDir() {
		importRoot = p
		err = filepath.WalkDir(p, func(fp string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if !d.IsDir() && strings.HasSuffix(d.Name(), ".proto") {
				rel, rErr := filepath.Rel(importRoot, fp)
				if rErr == nil {
					targets = append(targets, filepath.ToSlash(rel))
				}
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("failed to scan proto directory: %w", err)
		}
		if len(targets) == 0 {
			return nil, fmt.Errorf("no .proto files found in %s", p)
		}
		sort.Strings(targets)
	} else {
		importRoot = filepath.Dir(p)
		targets = []string{filepath.Base(p)}
	}

	compiler := protocompile.Compiler{
		Resolver: protocompile.WithStandardImports(&protocompile.SourceResolver{
			ImportPaths: []string{importRoot},
		}),
	}
	compiled, err := compiler.Compile(ctx, targets...)
	if err != nil {
		return nil, fmt.Errorf("failed to compile proto: %w", err)
	}

	files, err := buildRegistryFromLinkerFiles(compiled)
	if err != nil {
		return nil, fmt.Errorf("failed to build protobuf registry: %w", err)
	}
	services := extractGRPCServicesFromCompiled(compiled)

	bundle := &grpcProtoBundle{
		Files:    files,
		Services: services,
	}
	b.grpcMu.Lock()
	b.grpcProtos[args.ConnectionID] = bundle
	b.grpcMu.Unlock()
	return services, nil
}

func buildRegistryFromLinkerFiles(compiled linker.Files) (*protoregistry.Files, error) {
	files := new(protoregistry.Files)
	var addFile func(fd protoreflect.FileDescriptor) error
	addFile = func(fd protoreflect.FileDescriptor) error {
		if _, err := files.FindFileByPath(fd.Path()); err == nil {
			return nil
		}
		imports := fd.Imports()
		for i := 0; i < imports.Len(); i++ {
			if err := addFile(imports.Get(i).FileDescriptor); err != nil {
				return err
			}
		}
		return files.RegisterFile(fd)
	}
	for _, fd := range compiled {
		if err := addFile(fd); err != nil {
			return nil, err
		}
	}
	return files, nil
}

func extractGRPCServicesFromCompiled(compiled linker.Files) []GrpcServiceInfo {
	services := make([]GrpcServiceInfo, 0)
	for _, fd := range compiled {
		services = append(services, extractGRPCServicesFromFile(fd)...)
	}
	return services
}

func extractGRPCServicesFromFile(fd protoreflect.FileDescriptor) []GrpcServiceInfo {
	svcs := fd.Services()
	out := make([]GrpcServiceInfo, 0, svcs.Len())
	for i := 0; i < svcs.Len(); i++ {
		svc := svcs.Get(i)
		methods := make([]GrpcMethodInfo, 0, svc.Methods().Len())
		for j := 0; j < svc.Methods().Len(); j++ {
			m := svc.Methods().Get(j)
			callType := "unary"
			switch {
			case m.IsStreamingClient() && m.IsStreamingServer():
				callType = "bidiStreaming"
			case m.IsStreamingClient():
				callType = "clientStreaming"
			case m.IsStreamingServer():
				callType = "serverStreaming"
			}
			methods = append(methods, GrpcMethodInfo{
				Name:       string(m.Name()),
				FullName:   "/" + string(svc.FullName()) + "/" + string(m.Name()),
				InputType:  string(m.Input().FullName()),
				OutputType: string(m.Output().FullName()),
				CallType:   callType,
			})
		}
		out = append(out, GrpcServiceInfo{
			Name:     string(svc.Name()),
			FullName: string(svc.FullName()),
			Methods:  methods,
		})
	}
	return out
}

func normalizeGRPCAddress(raw string) (target string, useTLS bool) {
	addr := strings.TrimSpace(raw)
	switch {
	case strings.HasPrefix(addr, "grpcs://"):
		return strings.TrimRight(strings.TrimPrefix(addr, "grpcs://"), "/"), true
	case strings.HasPrefix(addr, "https://"):
		return strings.TrimRight(strings.TrimPrefix(addr, "https://"), "/"), true
	case strings.HasPrefix(addr, "grpc://"):
		return strings.TrimRight(strings.TrimPrefix(addr, "grpc://"), "/"), false
	case strings.HasPrefix(addr, "http://"):
		return strings.TrimRight(strings.TrimPrefix(addr, "http://"), "/"), false
	default:
		return strings.TrimRight(addr, "/"), false
	}
}

func (b *MigratedBackend) getGRPCConn(address string) (*grpc.ClientConn, error) {
	target, useTLS := normalizeGRPCAddress(address)
	if target == "" {
		return nil, fmt.Errorf("invalid gRPC address: empty")
	}
	key := fmt.Sprintf("%v|%s", useTLS, target)

	b.grpcMu.Lock()
	if conn, ok := b.grpcConns[key]; ok && conn != nil {
		b.grpcMu.Unlock()
		return conn, nil
	}
	b.grpcMu.Unlock()

	creds := insecure.NewCredentials()
	if useTLS {
		creds = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	}
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(creds))
	if err != nil {
		return nil, fmt.Errorf("failed to connect to gRPC server %s: %w", address, err)
	}

	b.grpcMu.Lock()
	if existing, ok := b.grpcConns[key]; ok && existing != nil {
		b.grpcMu.Unlock()
		_ = conn.Close()
		return existing, nil
	}
	b.grpcConns[key] = conn
	b.grpcMu.Unlock()
	return conn, nil
}

func (b *MigratedBackend) registerGRPCCancel(address string, cancel context.CancelFunc) {
	target, useTLS := normalizeGRPCAddress(address)
	key := fmt.Sprintf("%v|%s", useTLS, target)
	b.grpcMu.Lock()
	if b.grpcCancels == nil {
		b.grpcCancels = make(map[string][]context.CancelFunc)
	}
	b.grpcCancels[key] = append(b.grpcCancels[key], cancel)
	b.grpcMu.Unlock()
}

func (b *MigratedBackend) GrpcDisconnect(_ context.Context, args GrpcDisconnectArgs) error {
	target, useTLS := normalizeGRPCAddress(args.Address)
	keys := []string{
		fmt.Sprintf("%v|%s", useTLS, target),
		fmt.Sprintf("false|%s", target),
		fmt.Sprintf("true|%s", target),
	}

	b.grpcMu.Lock()
	var conns []*grpc.ClientConn
	var cancels []context.CancelFunc
	for _, k := range keys {
		if c, ok := b.grpcConns[k]; ok && c != nil {
			conns = append(conns, c)
			delete(b.grpcConns, k)
		}
		if cs, ok := b.grpcCancels[k]; ok {
			cancels = append(cancels, cs...)
			delete(b.grpcCancels, k)
		}
	}
	b.grpcMu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	for _, c := range conns {
		_ = c.Close()
	}
	return nil
}

func (b *MigratedBackend) reflectGRPCServices(ctx context.Context, address string) (*grpcProtoBundle, error) {
	conn, err := b.getGRPCConn(address)
	if err != nil {
		return nil, err
	}

	fdMap, err := reflectViaV1(ctx, conn)
	if err != nil {
		st, ok := status.FromError(err)
		if ok && (st.Code() == codes.Unimplemented || st.Code() == codes.NotFound) {
			fdMap, err = reflectViaV1Alpha(ctx, conn)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("gRPC server reflection failed: %w", err)
	}

	fdSet := &descriptorpb.FileDescriptorSet{}
	names := make([]string, 0, len(fdMap))
	for name := range fdMap {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fdSet.File = append(fdSet.File, fdMap[name])
	}

	files, err := protodesc.NewFiles(fdSet)
	if err != nil {
		return nil, fmt.Errorf("failed to construct reflected descriptor pool: %w", err)
	}

	var services []GrpcServiceInfo
	files.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		for _, svc := range extractGRPCServicesFromFile(fd) {
			if strings.HasPrefix(svc.FullName, "grpc.reflection.") {
				continue
			}
			services = append(services, svc)
		}
		return true
	})
	sort.Slice(services, func(i, j int) bool {
		return services[i].FullName < services[j].FullName
	})

	return &grpcProtoBundle{
		Files:    files,
		Services: services,
	}, nil
}

func reflectViaV1(ctx context.Context, conn *grpc.ClientConn) (map[string]*descriptorpb.FileDescriptorProto, error) {
	client := grpc_reflection_v1.NewServerReflectionClient(conn)
	stream, err := client.ServerReflectionInfo(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stream.CloseSend() }()

	if err := stream.Send(&grpc_reflection_v1.ServerReflectionRequest{
		MessageRequest: &grpc_reflection_v1.ServerReflectionRequest_ListServices{ListServices: ""},
	}); err != nil {
		return nil, err
	}
	resp, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	if errResp := resp.GetErrorResponse(); errResp != nil {
		return nil, status.Error(codes.Code(errResp.ErrorCode), errResp.ErrorMessage)
	}
	listResp := resp.GetListServicesResponse()
	if listResp == nil {
		return nil, fmt.Errorf("unexpected empty list_services response")
	}

	fdMap := make(map[string]*descriptorpb.FileDescriptorProto)
	fetchSymbol := func(sym string) error {
		if err := stream.Send(&grpc_reflection_v1.ServerReflectionRequest{
			MessageRequest: &grpc_reflection_v1.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: sym},
		}); err != nil {
			return err
		}
		r, rErr := stream.Recv()
		if rErr != nil {
			return rErr
		}
		if er := r.GetErrorResponse(); er != nil {
			return status.Error(codes.Code(er.ErrorCode), er.ErrorMessage)
		}
		fdr := r.GetFileDescriptorResponse()
		if fdr == nil {
			return nil
		}
		for _, raw := range fdr.FileDescriptorProto {
			fdp := &descriptorpb.FileDescriptorProto{}
			if uErr := proto.Unmarshal(raw, fdp); uErr == nil && fdp.GetName() != "" {
				fdMap[fdp.GetName()] = fdp
			}
		}
		return nil
	}

	for _, svc := range listResp.Service {
		if strings.HasPrefix(svc.Name, "grpc.reflection.") {
			continue
		}
		if err := fetchSymbol(svc.Name); err != nil {
			return nil, err
		}
	}

	// Fetch any missing transitive dependencies
	for {
		missing := findMissingDep(fdMap)
		if missing == "" {
			break
		}
		if err := stream.Send(&grpc_reflection_v1.ServerReflectionRequest{
			MessageRequest: &grpc_reflection_v1.ServerReflectionRequest_FileByFilename{FileByFilename: missing},
		}); err != nil {
			return nil, err
		}
		r, rErr := stream.Recv()
		if rErr != nil {
			return nil, rErr
		}
		fdr := r.GetFileDescriptorResponse()
		if fdr == nil {
			break
		}
		added := false
		for _, raw := range fdr.FileDescriptorProto {
			fdp := &descriptorpb.FileDescriptorProto{}
			if uErr := proto.Unmarshal(raw, fdp); uErr == nil && fdp.GetName() != "" {
				if _, exists := fdMap[fdp.GetName()]; !exists {
					fdMap[fdp.GetName()] = fdp
					added = true
				}
			}
		}
		if !added {
			break
		}
	}
	return fdMap, nil
}

func reflectViaV1Alpha(ctx context.Context, conn *grpc.ClientConn) (map[string]*descriptorpb.FileDescriptorProto, error) {
	client := grpc_reflection_v1alpha.NewServerReflectionClient(conn)
	stream, err := client.ServerReflectionInfo(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stream.CloseSend() }()

	if err := stream.Send(&grpc_reflection_v1alpha.ServerReflectionRequest{
		MessageRequest: &grpc_reflection_v1alpha.ServerReflectionRequest_ListServices{ListServices: ""},
	}); err != nil {
		return nil, err
	}
	resp, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	if errResp := resp.GetErrorResponse(); errResp != nil {
		return nil, status.Error(codes.Code(errResp.ErrorCode), errResp.ErrorMessage)
	}
	listResp := resp.GetListServicesResponse()
	if listResp == nil {
		return nil, fmt.Errorf("unexpected empty list_services response")
	}

	fdMap := make(map[string]*descriptorpb.FileDescriptorProto)
	for _, svc := range listResp.Service {
		if strings.HasPrefix(svc.Name, "grpc.reflection.") {
			continue
		}
		if err := stream.Send(&grpc_reflection_v1alpha.ServerReflectionRequest{
			MessageRequest: &grpc_reflection_v1alpha.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: svc.Name},
		}); err != nil {
			return nil, err
		}
		r, rErr := stream.Recv()
		if rErr != nil {
			return nil, rErr
		}
		if fdr := r.GetFileDescriptorResponse(); fdr != nil {
			for _, raw := range fdr.FileDescriptorProto {
				fdp := &descriptorpb.FileDescriptorProto{}
				if uErr := proto.Unmarshal(raw, fdp); uErr == nil && fdp.GetName() != "" {
					fdMap[fdp.GetName()] = fdp
				}
			}
		}
	}
	for {
		missing := findMissingDep(fdMap)
		if missing == "" {
			break
		}
		if err := stream.Send(&grpc_reflection_v1alpha.ServerReflectionRequest{
			MessageRequest: &grpc_reflection_v1alpha.ServerReflectionRequest_FileByFilename{FileByFilename: missing},
		}); err != nil {
			return nil, err
		}
		r, rErr := stream.Recv()
		if rErr != nil {
			return nil, rErr
		}
		fdr := r.GetFileDescriptorResponse()
		if fdr == nil {
			break
		}
		added := false
		for _, raw := range fdr.FileDescriptorProto {
			fdp := &descriptorpb.FileDescriptorProto{}
			if uErr := proto.Unmarshal(raw, fdp); uErr == nil && fdp.GetName() != "" {
				if _, exists := fdMap[fdp.GetName()]; !exists {
					fdMap[fdp.GetName()] = fdp
					added = true
				}
			}
		}
		if !added {
			break
		}
	}
	return fdMap, nil
}

func findMissingDep(fdMap map[string]*descriptorpb.FileDescriptorProto) string {
	for _, fdp := range fdMap {
		for _, dep := range fdp.GetDependency() {
			if _, ok := fdMap[dep]; !ok {
				return dep
			}
		}
	}
	return ""
}

func (b *MigratedBackend) resolveGRPCMethod(ctx context.Context, connectionID, address, serviceName, methodName string) (protoreflect.MethodDescriptor, error) {
	findInBundle := func(bundle *grpcProtoBundle) protoreflect.MethodDescriptor {
		if bundle == nil || bundle.Files == nil {
			return nil
		}
		svcClean := strings.TrimPrefix(serviceName, "/")
		var found protoreflect.MethodDescriptor
		bundle.Files.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
			for i := 0; i < fd.Services().Len(); i++ {
				svc := fd.Services().Get(i)
				if string(svc.FullName()) == svcClean || string(svc.Name()) == svcClean {
					if md := svc.Methods().ByName(protoreflect.Name(methodName)); md != nil {
						found = md
						return false
					}
				}
			}
			return true
		})
		return found
	}

	b.grpcMu.Lock()
	bundle := b.grpcProtos[connectionID]
	b.grpcMu.Unlock()

	if md := findInBundle(bundle); md != nil {
		return md, nil
	}

	// Auto-fallback to gRPC Server Reflection when no .proto was loaded
	reflected, rErr := b.reflectGRPCServices(ctx, address)
	if rErr == nil {
		b.grpcMu.Lock()
		b.grpcProtos[connectionID] = reflected
		b.grpcMu.Unlock()
		if md := findInBundle(reflected); md != nil {
			return md, nil
		}
	}

	if bundle == nil {
		return nil, fmt.Errorf("no proto schema loaded for connection %q (and server reflection unavailable)", connectionID)
	}
	return nil, fmt.Errorf("method %s/%s not found in loaded proto schema", serviceName, methodName)
}

func buildGRPCOutgoingCtx(ctx context.Context, entries []GrpcMetadataEntry) context.Context {
	if len(entries) == 0 {
		return ctx
	}
	pairs := make([]string, 0, len(entries)*2)
	for _, md := range entries {
		k := strings.ToLower(strings.TrimSpace(md.Key))
		if k != "" {
			pairs = append(pairs, k, md.Value)
		}
	}
	if len(pairs) == 0 {
		return ctx
	}
	return metadata.NewOutgoingContext(ctx, metadata.Pairs(pairs...))
}

func metadataToEntries(md metadata.MD) []GrpcMetadataEntry {
	out := make([]GrpcMetadataEntry, 0, len(md))
	keys := make([]string, 0, len(md))
	for k := range md {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, v := range md.Get(k) {
			out = append(out, GrpcMetadataEntry{Key: k, Value: v})
		}
	}
	return out
}

func marshalDynamicMessageJSON(msg *dynamicpb.Message) (string, error) {
	b, err := grpcJSONMarshaler.Marshal(msg)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func unmarshalDynamicMessageJSON(desc protoreflect.MessageDescriptor, rawJSON string) (*dynamicpb.Message, error) {
	msg := dynamicpb.NewMessage(desc)
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" {
		trimmed = "{}"
	}
	if err := protojson.Unmarshal([]byte(trimmed), msg); err != nil {
		return nil, fmt.Errorf("invalid request JSON: %w", err)
	}
	return msg, nil
}

func (b *MigratedBackend) GrpcCallUnary(ctx context.Context, args GrpcCallUnaryArgs) (GrpcResponse, error) {
	conn, err := b.getGRPCConn(args.Address)
	if err != nil {
		return GrpcResponse{}, err
	}
	md, err := b.resolveGRPCMethod(ctx, args.ConnectionID, args.Address, args.ServiceName, args.MethodName)
	if err != nil {
		return GrpcResponse{}, err
	}
	reqMsg, err := unmarshalDynamicMessageJSON(md.Input(), args.RequestJSON)
	if err != nil {
		return GrpcResponse{}, err
	}
	respMsg := dynamicpb.NewMessage(md.Output())

	fullMethod := fmt.Sprintf("/%s/%s", md.Parent().FullName(), md.Name())
	callCtx := buildGRPCOutgoingCtx(ctx, args.Metadata)
	var respHeader, respTrailer metadata.MD

	t0 := time.Now()
	err = conn.Invoke(callCtx, fullMethod, reqMsg, respMsg, grpc.Header(&respHeader), grpc.Trailer(&respTrailer))
	elapsed := uint64(time.Since(t0).Milliseconds())
	if err != nil {
		return GrpcResponse{}, fmt.Errorf("gRPC call failed: %w", err)
	}

	bodyJSON, err := marshalDynamicMessageJSON(respMsg)
	if err != nil {
		return GrpcResponse{}, fmt.Errorf("failed to serialize response: %w", err)
	}

	outMeta := append(metadataToEntries(respHeader), metadataToEntries(respTrailer)...)
	return GrpcResponse{
		StatusCode:    0,
		StatusMessage: "OK",
		Body:          bodyJSON,
		TimeMs:        elapsed,
		Metadata:      outMeta,
	}, nil
}

func (b *MigratedBackend) GrpcCallServerStream(ctx context.Context, args GrpcCallUnaryArgs) error {
	conn, err := b.getGRPCConn(args.Address)
	if err != nil {
		return err
	}
	md, err := b.resolveGRPCMethod(ctx, args.ConnectionID, args.Address, args.ServiceName, args.MethodName)
	if err != nil {
		return err
	}
	reqMsg, err := unmarshalDynamicMessageJSON(md.Input(), args.RequestJSON)
	if err != nil {
		return err
	}

	fullMethod := fmt.Sprintf("/%s/%s", md.Parent().FullName(), md.Name())
	streamCtx, cancel := context.WithCancel(context.Background())
	b.registerGRPCCancel(args.Address, cancel)
	callCtx := buildGRPCOutgoingCtx(streamCtx, args.Metadata)

	stream, err := conn.NewStream(callCtx, &grpc.StreamDesc{
		StreamName:    string(md.Name()),
		ServerStreams: true,
	}, fullMethod)
	if err != nil {
		cancel()
		return fmt.Errorf("gRPC streaming call failed: %w", err)
	}
	if err := stream.SendMsg(reqMsg); err != nil {
		cancel()
		return fmt.Errorf("gRPC stream send failed: %w", err)
	}
	if err := stream.CloseSend(); err != nil {
		cancel()
		return fmt.Errorf("gRPC stream closeSend failed: %w", err)
	}

	eventName := "grpc:stream:" + args.ConnectionID
	outputDesc := md.Output()
	go func() {
		defer cancel()
		start := time.Now()
		var msgCount uint64
		for {
			outMsg := dynamicpb.NewMessage(outputDesc)
			rErr := stream.RecvMsg(outMsg)
			if errors.Is(rErr, io.EOF) {
				break
			}
			if rErr != nil {
				b.emit(eventName, map[string]any{
					"type":    "error",
					"message": fmt.Sprintf("Stream error: %v", rErr),
				})
				break
			}
			bodyJSON, mErr := marshalDynamicMessageJSON(outMsg)
			if mErr != nil {
				b.emit(eventName, map[string]any{
					"type":    "error",
					"message": fmt.Sprintf("Decode error: %v", mErr),
				})
				continue
			}
			b.emit(eventName, map[string]any{
				"type":   "message",
				"body":   bodyJSON,
				"index":  msgCount,
				"timeMs": uint64(time.Since(start).Milliseconds()),
			})
			msgCount++
		}
		b.emit(eventName, map[string]any{
			"type":         "complete",
			"messageCount": msgCount,
			"timeMs":       uint64(time.Since(start).Milliseconds()),
		})
	}()
	return nil
}

func (b *MigratedBackend) GrpcCallClientStream(ctx context.Context, args GrpcCallStreamArgs) (GrpcResponse, error) {
	conn, err := b.getGRPCConn(args.Address)
	if err != nil {
		return GrpcResponse{}, err
	}
	md, err := b.resolveGRPCMethod(ctx, args.ConnectionID, args.Address, args.ServiceName, args.MethodName)
	if err != nil {
		return GrpcResponse{}, err
	}

	encodedMsgs := make([]*dynamicpb.Message, 0, len(args.MessagesJSON))
	for i, raw := range args.MessagesJSON {
		m, uErr := unmarshalDynamicMessageJSON(md.Input(), raw)
		if uErr != nil {
			return GrpcResponse{}, fmt.Errorf("message %d: %w", i, uErr)
		}
		encodedMsgs = append(encodedMsgs, m)
	}

	fullMethod := fmt.Sprintf("/%s/%s", md.Parent().FullName(), md.Name())
	callCtx := buildGRPCOutgoingCtx(ctx, args.Metadata)
	start := time.Now()
	stream, err := conn.NewStream(callCtx, &grpc.StreamDesc{
		StreamName:    string(md.Name()),
		ClientStreams: true,
	}, fullMethod)
	if err != nil {
		return GrpcResponse{}, fmt.Errorf("gRPC client streaming failed: %w", err)
	}

	eventName := "grpc:stream:" + args.ConnectionID
	for i, msg := range encodedMsgs {
		if err := stream.SendMsg(msg); err != nil {
			return GrpcResponse{}, fmt.Errorf("gRPC client stream send %d failed: %w", i, err)
		}
		b.emit(eventName, map[string]any{
			"type":   "sent",
			"index":  i,
			"timeMs": uint64(time.Since(start).Milliseconds()),
		})
	}
	if err := stream.CloseSend(); err != nil {
		return GrpcResponse{}, fmt.Errorf("gRPC client stream closeSend failed: %w", err)
	}

	outMsg := dynamicpb.NewMessage(md.Output())
	if err := stream.RecvMsg(outMsg); err != nil {
		return GrpcResponse{}, fmt.Errorf("gRPC client streaming failed: %w", err)
	}
	elapsed := uint64(time.Since(start).Milliseconds())
	bodyJSON, err := marshalDynamicMessageJSON(outMsg)
	if err != nil {
		return GrpcResponse{}, fmt.Errorf("failed to serialize response: %w", err)
	}

	b.emit(eventName, map[string]any{
		"type":         "complete",
		"messageCount": len(encodedMsgs),
		"timeMs":       elapsed,
	})

	hdr, _ := stream.Header()
	trl := stream.Trailer()
	outMeta := append(metadataToEntries(hdr), metadataToEntries(trl)...)
	return GrpcResponse{
		StatusCode:    0,
		StatusMessage: "OK",
		Body:          bodyJSON,
		TimeMs:        elapsed,
		Metadata:      outMeta,
	}, nil
}

func (b *MigratedBackend) GrpcCallBidiStream(ctx context.Context, args GrpcCallStreamArgs) (GrpcResponse, error) {
	conn, err := b.getGRPCConn(args.Address)
	if err != nil {
		return GrpcResponse{}, err
	}
	md, err := b.resolveGRPCMethod(ctx, args.ConnectionID, args.Address, args.ServiceName, args.MethodName)
	if err != nil {
		return GrpcResponse{}, err
	}

	encodedMsgs := make([]*dynamicpb.Message, 0, len(args.MessagesJSON))
	for i, raw := range args.MessagesJSON {
		m, uErr := unmarshalDynamicMessageJSON(md.Input(), raw)
		if uErr != nil {
			return GrpcResponse{}, fmt.Errorf("message %d: %w", i, uErr)
		}
		encodedMsgs = append(encodedMsgs, m)
	}

	fullMethod := fmt.Sprintf("/%s/%s", md.Parent().FullName(), md.Name())
	callCtx := buildGRPCOutgoingCtx(ctx, args.Metadata)
	start := time.Now()
	stream, err := conn.NewStream(callCtx, &grpc.StreamDesc{
		StreamName:    string(md.Name()),
		ClientStreams: true,
		ServerStreams: true,
	}, fullMethod)
	if err != nil {
		return GrpcResponse{}, fmt.Errorf("gRPC bidi streaming failed: %w", err)
	}

	eventName := "grpc:stream:" + args.ConnectionID
	for i, msg := range encodedMsgs {
		if err := stream.SendMsg(msg); err != nil {
			return GrpcResponse{}, fmt.Errorf("gRPC bidi send %d failed: %w", i, err)
		}
		b.emit(eventName, map[string]any{
			"type":   "sent",
			"index":  i,
			"timeMs": uint64(time.Since(start).Milliseconds()),
		})
	}
	if err := stream.CloseSend(); err != nil {
		return GrpcResponse{}, fmt.Errorf("gRPC bidi closeSend failed: %w", err)
	}

	var recvMsgs []json.RawMessage
	var lastBody string
	var recvCount uint64
	for {
		outMsg := dynamicpb.NewMessage(md.Output())
		rErr := stream.RecvMsg(outMsg)
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			b.emit(eventName, map[string]any{
				"type":    "error",
				"message": fmt.Sprintf("Bidi stream error: %v", rErr),
			})
			return GrpcResponse{}, fmt.Errorf("gRPC bidi streaming failed: %w", rErr)
		}
		bodyJSON, mErr := marshalDynamicMessageJSON(outMsg)
		if mErr != nil {
			continue
		}
		lastBody = bodyJSON
		recvMsgs = append(recvMsgs, json.RawMessage(bodyJSON))
		b.emit(eventName, map[string]any{
			"type":   "message",
			"body":   bodyJSON,
			"index":  recvCount,
			"timeMs": uint64(time.Since(start).Milliseconds()),
		})
		recvCount++
	}

	elapsed := uint64(time.Since(start).Milliseconds())
	b.emit(eventName, map[string]any{
		"type":         "complete",
		"messageCount": recvCount,
		"timeMs":       elapsed,
	})

	summaryBody := lastBody
	if len(recvMsgs) > 1 {
		if arr, mErr := json.MarshalIndent(recvMsgs, "", "  "); mErr == nil {
			summaryBody = string(arr)
		}
	}
	hdr, _ := stream.Header()
	trl := stream.Trailer()
	outMeta := append(metadataToEntries(hdr), metadataToEntries(trl)...)
	return GrpcResponse{
		StatusCode:    0,
		StatusMessage: "OK",
		Body:          summaryBody,
		TimeMs:        elapsed,
		Metadata:      outMeta,
	}, nil
}
