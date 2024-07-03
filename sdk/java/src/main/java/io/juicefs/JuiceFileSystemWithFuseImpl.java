package io.juicefs;

import java.io.FileNotFoundException;
import java.io.IOException;
import java.net.URI;
import java.net.URISyntaxException;
import java.util.Arrays;
import org.apache.hadoop.conf.Configuration;
import org.apache.hadoop.fs.FSDataInputStream;
import org.apache.hadoop.fs.FSDataOutputStream;
import org.apache.hadoop.fs.FileStatus;
import org.apache.hadoop.fs.FileSystem;
import org.apache.hadoop.fs.Path;
import org.apache.hadoop.fs.RawLocalFileSystem;
import org.apache.hadoop.fs.permission.FsPermission;
import org.apache.hadoop.security.UserGroupInformation;
import org.apache.hadoop.util.Progressable;

import io.juicefs.exception.MountPointNotExistException;

public class JuiceFileSystemWithFuseImpl extends FileSystem {
    private String mountPoint;
    private RawLocalFileSystem localFs;
    private String name;
    private URI uri;
    private String homeDirPrefix = "/user";
    private UserGroupInformation ugi;
    private String user;
    private Path workingDir;

    public JuiceFileSystemWithFuseImpl() {}

    @Override
    public void initialize(URI uri, Configuration conf) throws IOException {
        super.initialize(uri, conf);
        setConf(conf);
        this.uri = uri;
        this.name = conf.get("juicefs.name", uri.getHost());
        if (null == name) {
            throw new IOException("name is required");
        }
        if (!name.startsWith("juicefs-hadoop")) {
            throw new IOException("hadoop sdk can only use volume name starts with juicefs-hadoop");
        }
        initMountPoint(name);
        // init local file system
        localFs = new RawLocalFileSystem();
        try {
            localFs.initialize(new URI("file://" + name), conf);
        } catch (URISyntaxException e) {
            throw new IOException("Invalid URI for local file system", e);
        }
        this.ugi = UserGroupInformation.getCurrentUser();
        this.user = ugi.getShortUserName();
        this.workingDir = getHomeDirectory();
        LOG.info("JuiceFileSystemWithFuseImpl initialized successfully");
    }

    private void initMountPoint(String name) throws MountPointNotExistException {
        // check mount point with name
        java.nio.file.Path mountPoint = java.nio.file.Paths.get("/" + name);
        if (!java.nio.file.Files.isDirectory(mountPoint)) {
            throw new MountPointNotExistException("mount point " + mountPoint.toAbsolutePath() + " not exist");
        }
        this.mountPoint = "/" + name;
    }

    @Override
    public URI getUri() {
        return uri;
    }

    @Override
    public Path getHomeDirectory() {
        return makeQualified(new Path(homeDirPrefix + "/" + user));
    }

    @Override
    public FSDataInputStream open(Path f, int bufferSize) throws IOException {
        Path realPath = getRealLocalPath(f);
        LOG.info("Opening file " + realPath);
        return localFs.open(realPath, bufferSize);
    }

    @Override
    public FSDataOutputStream create(Path f, FsPermission permission, boolean overwrite,
            int bufferSize, short replication, long blockSize, Progressable progress)
            throws IOException {
        Path realPath = getRealLocalPath(f);
        LOG.info("Creating file " + realPath);
        return localFs.create(realPath, permission, overwrite, bufferSize, replication, blockSize,
                progress);
    }

    @Override
    public FSDataOutputStream append(Path f, int bufferSize, Progressable progress)
            throws IOException {
        Path realPath = getRealLocalPath(f);
        LOG.info("Appending to file " + realPath);
        return localFs.append(realPath, bufferSize, progress);
    }

    @Override
    public boolean rename(Path src, Path dst) throws IOException {
        Path realSrcPath = getRealLocalPath(src);
        Path realDstPath = getRealLocalPath(dst);
        LOG.info("Renaming file from " + realSrcPath + " to " + realDstPath);
        return localFs.rename(realSrcPath, realDstPath);
    }

    @Override
    public boolean delete(Path f, boolean recursive) throws IOException {
        Path realPath = getRealLocalPath(f);
        LOG.info("Deleting file " + realPath);
        return localFs.delete(realPath, recursive);
    }

    @Override
    public FileStatus[] listStatus(Path f) throws FileNotFoundException, IOException {
        Path realPath = getRealLocalPath(f);
        LOG.info("Listing status for path " + realPath);
        FileStatus[] juicefsStatuses = Arrays.stream(localFs.listStatus(realPath))
            .map(this::convertToJuicefsFileStatus)
            .toArray(FileStatus[]::new);
        LOG.debug("List status: " + Arrays.toString(juicefsStatuses));
        return juicefsStatuses;
    }

    @Override
    public void setWorkingDirectory(Path newDir) {
        workingDir = fixRelativePart(newDir);
        checkPath(workingDir);
    }

    @Override
    public Path getWorkingDirectory() {
        return workingDir;
    }

    @Override
    public boolean mkdirs(Path f, FsPermission permission) throws IOException {
        Path realPath = getRealLocalPath(f);
        LOG.info("Creating directory " + realPath);
        return localFs.mkdirs(realPath, permission);
    }

    @Override
    public FileStatus getFileStatus(Path f) throws IOException {
        Path realPath = getRealLocalPath(f);
        LOG.info("Getting file status for " + realPath);
        FileStatus fileStatus = localFs.getFileStatus(realPath);
        FileStatus juicefsFileStatus = convertToJuicefsFileStatus(fileStatus);
        if (LOG.isDebugEnabled()) {
            LOG.debug("File status: " + juicefsFileStatus);
        }
        return juicefsFileStatus;
    }

    @Override
    public boolean truncate(Path f, long newLength) throws IOException {
        Path realPath = getRealLocalPath(f);
        LOG.info("Truncating file " + realPath + " to length " + newLength);
        return localFs.truncate(realPath, newLength);
    }

    @Override
    public boolean supportsSymlinks() {
        return false;
    }

    @Override
    public String getScheme() {
        return uri.getScheme();
    }

    @Override
    public String toString() {
        return uri.toString();
    }

    private Path getRealLocalPath(Path path) {
        if (path.toUri().getPath().startsWith(mountPoint)) {
            return path;
        } else {
            Path realLocalPath = new Path(mountPoint + path.toUri().getPath());
            LOG.info("The mount point path is " + mountPoint + " and the real local path is " + realLocalPath);
            return realLocalPath;
        }
    }

    //convert locafs returned FileStatus schema to juicefs:// schema
    private FileStatus convertToJuicefsFileStatus(FileStatus status) {
        //get Path from status and convert to juicefs:// schema
        String localPath = status.getPath().toUri().getPath();
        //remove the mount point prefix
        String juicefsPath = localPath.substring(mountPoint.length());
        Path path = makeQualified(new Path(juicefsPath));
        return new FileStatus(status.getLen(), status.isDirectory(), status.getReplication(), 
        status.getBlockSize(), status.getModificationTime(), status.getAccessTime(), status.getPermission(), 
        status.getOwner(), status.getGroup(), path);
    }
}
