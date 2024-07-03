package io.juicefs.exception;

import java.io.IOException;

public class MountPointNotExistException extends IOException {
  protected static final long serialVersionUID = 1L;

  public MountPointNotExistException(String message) {
    super(message);
  }
}
