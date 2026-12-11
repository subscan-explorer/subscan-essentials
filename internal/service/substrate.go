package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/itering/subscan/share/metrics"
	"github.com/itering/subscan/util/mq"
	"github.com/itering/substrate-api-rpc/model"
	"github.com/itering/substrate-api-rpc/storage"
	"sync"
	"time"

	"log"

	"github.com/itering/subscan/util"
	"github.com/itering/substrate-api-rpc/rpc"
	"github.com/itering/substrate-api-rpc/websocket"
)

const (
	FinalizedWaitingBlockCount = 2
	BlockTime                  = 6
	ChainFinalizedHead         = "chain_finalizedHead"
	StateRuntimeVersion        = "state_runtimeVersion"
)

var (
	onceFinHead sync.Once
)

type SubscribeService struct {
	*Service
	newFinHead        chan bool
	lastBlock         int64
	finalizedBlockNum int64
}

func (s *Service) initSubscribeService() *SubscribeService {
	return &SubscribeService{
		Service:    s,
		newFinHead: make(chan bool, 1),
	}
}

func (s *SubscribeService) parser(message []byte) (err error) {
	var j model.JsonRpcResult
	if err = json.Unmarshal(message, &j); err != nil {
		return err
	}
	switch j.Method {
	case ChainFinalizedHead:
		r := j.ToNewHead()
		_ = s.updateChainMetadata(map[string]interface{}{"finalized_blockNum": util.HexToNumStr(r.Number)})
		s.finalizedBlockNum = util.U256(r.Number).Int64()
		s.newFinHead <- true
	case StateRuntimeVersion:
		r := j.ToRuntimeVersion()
		// _ = s.regRuntimeVersion(r.ImplName, r.SpecVersion)
		_ = s.updateChainMetadata(map[string]interface{}{"implName": r.ImplName, "specVersion": r.SpecVersion})
		util.CurrentRuntimeSpecVersion = r.SpecVersion
	default:
		return
	}
	return
}

func (s *SubscribeService) subscribeFetchBlock(ctx context.Context) {
	for {
		select {
		case <-s.newFinHead:

			if s.finalizedBlockNum == 0 {
				time.Sleep(BlockTime * time.Second)
				return
			}

			lastNum, _ := s.dao.GetFillFinalizedBlockNum(ctx)
			metrics.SubBlockGauge("finalized", uint64(s.finalizedBlockNum))
			metrics.SubBlockGauge("fill-finalized", uint64(lastNum))
			startBlock := int64(lastNum)
			if s.lastBlock > 0 {
				startBlock = s.lastBlock + 1
			}
			for i := startBlock; i <= s.finalizedBlockNum-FinalizedWaitingBlockCount; i++ {
				_ = mq.Instant.Publish("block", "block", map[string]interface{}{"block_num": i})
				util.Logger().Info(fmt.Sprintf("Publish block num %d", i))
				s.lastBlock = i
			}
		case <-ctx.Done():
			return
		}
	}
}

const (
	wsBlockHash = iota + 1
	wsBlock
	wsEvent
	wsSpec
	wsSessionIndex
)

func (s *Service) FillBlockData(ctx context.Context, blockNum uint, force bool) (err error) {
	block := s.dao.GetBlockByNum(ctx, blockNum)
	if block != nil && block.Finalized && !block.CodecError && !force {
		return nil
	}
	defer func() {
		if err != nil {
			metrics.SubBlockFillError.Inc()
		}
	}()

	pc, err := websocket.Init()
	if err != nil {
		return fmt.Errorf("websocket pool error: %v", err)
	}
	defer pc.Close()

	now := time.Now()
	v := &model.JsonRpcResult{}

	// SendWsRequest does not mark a passed-in connection unusable on error.
	request := func(action []byte) error {
		if err := websocket.SendWsRequest(pc.Conn, v, action); err != nil {
			pc.MarkUnusable()
			return fmt.Errorf("websocket send error: %v", err)
		}
		return nil
	}

	// Block Hash
	if err = request(rpc.ChainGetBlockHash(wsBlockHash, int(blockNum))); err != nil {
		return err
	}
	blockHash, err := v.ToString()
	if err != nil || blockHash == "" {
		return fmt.Errorf("ChainGetBlockHash get error %v", err)
	}
	util.Logger().Info(fmt.Sprintf("Block num %d hash %s", blockNum, blockHash))

	// block
	if err = request(rpc.ChainGetBlock(wsBlock, blockHash)); err != nil {
		return err
	}
	rpcBlock := v.ToBlock()
	if rpcBlock == nil {
		return errors.New("nil block data")
	}

	// event
	if err = request(rpc.StateGetStorage(wsEvent, util.EventStorageKey, blockHash)); err != nil {
		return err
	}
	event, _ := v.ToString()
	if event == "" && blockNum > 0 {
		return errors.New("nil event data")
	}

	// runtime
	if err = request(rpc.ChainGetRuntimeVersion(wsSpec, blockHash)); err != nil {
		return err
	}
	var specVersion int

	if r := v.ToRuntimeVersion(); r == nil {
		specVersion = s.GetCurrentRuntimeSpecVersion(blockNum)
	} else {
		specVersion = r.SpecVersion
		_ = s.regRuntimeVersion(ctx, r.ImplName, specVersion, blockNum, blockHash)
	}

	if specVersion > util.CurrentRuntimeSpecVersion {
		util.CurrentRuntimeSpecVersion = specVersion
	}

	if specVersion == -1 {
		return errors.New("nil runtime version")
	}

	// session index
	if err = request(rpc.StateGetStorage(wsSessionIndex, util.SessionIndexStorageKey, blockHash)); err != nil {
		return err
	}

	var sessionIndex uint
	sessionIndexData, err := v.ToString()
	if err == nil || sessionIndexData != "" {
		r, _, err := storage.Decode(sessionIndexData, "U32", nil)
		if err == nil {
			sessionIndex = uint(r.ToInt())
		}
	}

	var setFinalized = func() {
		_ = s.dao.SaveFillAlreadyFinalizedBlockNum(context.TODO(), int(blockNum))
	}
	// for Create
	if err = s.CreateChainBlock(ctx, blockHash, &rpcBlock.Block, event, specVersion, sessionIndex); err == nil {
		_ = s.dao.SaveFillAlreadyBlockNum(ctx, int(blockNum))
		util.Logger().Debug(fmt.Sprintf("Fill Block num %d hash %s use %d ms", blockNum, blockHash, time.Since(now).Milliseconds()))
		setFinalized()
	} else {
		log.Printf("Create chain block error %v", err)
	}
	return
}

func (s *Service) updateChainMetadata(metadata map[string]interface{}) (err error) {
	c := context.TODO()
	err = s.dao.SetMetadata(c, metadata)
	return
}
