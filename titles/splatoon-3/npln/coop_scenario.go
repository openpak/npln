package npln

// coop_scenario — nn.npln.toyohr.v1.CoopScenario: short codes for Eggstra Work and Salmon Run
// scenario documents stored in Ugcstore (RegisterDocument / ResolveCoopScenarioCode).

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/openpak/npln/internal/blob"
	toyohrpb "github.com/openpak/npln/proto/toyohr/v1"
	ugcpb "github.com/openpak/npln/proto/ugcstore/v1"
)

const scenarioAlphabet = "0123456789ABCDEFGHJKLMNPQRSTUVWXYZ"

type coopScenarioServer struct {
	toyohrpb.UnimplementedCoopScenarioServer
	ugc    *ugcStore
	mu     sync.Mutex
	file   string
	codes  map[string]string // short code -> ugcstore path
	loaded bool
}

func newCoopScenarioServer(ugc *ugcStore) *coopScenarioServer {
	rot := envOr("NPLN_ROTATION", "rotation.json")
	return &coopScenarioServer{
		ugc:   ugc,
		file:  filepath.Join(filepath.Dir(rot), "coopscenarios.json"),
		codes: map[string]string{},
	}
}

func (c *coopScenarioServer) initLocked() {
	if c.loaded {
		return
	}
	c.loaded = true
	var b []byte
	var err error
	if db := blob.Default(); db != nil {
		var ok bool
		b, ok, err = db.Get("coop_scenarios", "all")
		if err == nil && !ok {
			if b, err = os.ReadFile(c.file); err == nil {
				_, err = db.Import("coop_scenarios", "all", b)
			}
		}
	} else {
		b, err = os.ReadFile(c.file)
	}
	if err == nil {
		_ = json.Unmarshal(b, &c.codes)
	}
	if c.codes == nil {
		c.codes = map[string]string{}
	}
}

func (c *coopScenarioServer) saveLocked() error {
	b, err := json.MarshalIndent(c.codes, "", " ")
	if err != nil {
		return err
	}
	if db := blob.Default(); db != nil {
		return db.Put("coop_scenarios", "all", b)
	}
	return writeAtomicFile(c.file, b, ".coopscenarios-*.tmp", nil)
}

func scenarioCodeForPath(path string) string {
	sum := sha256.Sum256([]byte(path))
	var out [16]byte
	for i := range out {
		out[i] = scenarioAlphabet[int(sum[i])%len(scenarioAlphabet)]
	}
	return string(out[:])
}

func (c *coopScenarioServer) RegisterDocument(ctx context.Context, req *toyohrpb.CoopScenarioRegisterDocumentRequest) (*toyohrpb.CoopScenarioRegisterDocumentResponse, error) {
	if callerUID(ctx) == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	_, path, err := splitDoc(req.GetName())
	if err != nil {
		return nil, err
	}
	c.ugc.mu.Lock()
	doc := c.ugc.docs[path]
	c.ugc.mu.Unlock()
	if doc == nil {
		_ = grpc.SendHeader(ctx, metadata.Pairs("content-length", "0"))
		return nil, notFound("Document", req.GetName())
	}

	code := scenarioCodeForPath(path)
	c.mu.Lock()
	c.initLocked()
	prev, exists := c.codes[code]
	if !exists || prev != path {
		c.codes[code] = path
		if err := c.saveLocked(); err != nil {
			c.mu.Unlock()
			return nil, status.Error(codes.Internal, "scenario code not persisted")
		}
	}
	c.mu.Unlock()

	full := tenantFromCtx(ctx) + "/coopScenarioCodes/" + code
	log.Printf("[CoopScenario] RegisterDocument %s -> %s", docKind(path), code)
	return &toyohrpb.CoopScenarioRegisterDocumentResponse{
		Code: &toyohrpb.CoopScenarioCode{Name: full},
	}, nil
}

func (c *coopScenarioServer) ResolveCoopScenarioCode(ctx context.Context, req *toyohrpb.ResolveCoopScenarioCodeRequest) (*toyohrpb.ResolveCoopScenarioCodeResponse, error) {
	if callerUID(ctx) == "" {
		return nil, status.Error(codes.Unauthenticated, "no bearer token for this call")
	}
	code := strings.ToUpper(strings.TrimSpace(lastSeg(req.GetName())))
	if code == "" {
		return nil, status.Error(codes.InvalidArgument, "missing scenario code")
	}
	c.mu.Lock()
	c.initLocked()
	path := c.codes[code]
	c.mu.Unlock()
	if path == "" {
		_ = grpc.SendHeader(ctx, metadata.Pairs("content-length", "0"))
		return nil, notFound("CoopScenarioCode", req.GetName())
	}
	c.ugc.mu.Lock()
	doc := c.ugc.docs[path]
	c.ugc.mu.Unlock()
	if doc == nil {
		_ = grpc.SendHeader(ctx, metadata.Pairs("content-length", "0"))
		return nil, notFound("Document", path)
	}
	var out *ugcpb.Document = named(doc, tenantFromCtx(ctx)+ugcDocsPart, path)
	return &toyohrpb.ResolveCoopScenarioCodeResponse{Document: out}, nil
}

func (c *coopScenarioServer) eraseUsers(set map[string]bool) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initLocked()
	removed := 0
	for code, path := range c.codes {
		if pathHasUser(path, set) {
			delete(c.codes, code)
			removed++
		}
	}
	if removed == 0 {
		return 0, nil
	}
	if err := c.saveLocked(); err != nil {
		return 0, err
	}
	return removed, nil
}
